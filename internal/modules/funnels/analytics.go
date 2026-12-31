package funnels

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// AnalyticsHandler handles funnel analytics HTTP requests.
type AnalyticsHandler struct {
	service *Service
	redis   *redis.Client
	db      *ent.Client
	logger  *zap.Logger
}

// NewAnalyticsHandler creates a new funnel analytics handler.
func NewAnalyticsHandler(service *Service, redisClient *redis.Client, db *ent.Client, logger *zap.Logger) *AnalyticsHandler {
	return &AnalyticsHandler{
		service: service,
		redis:   redisClient,
		db:      db,
		logger:  logger.Named("funnels.analytics"),
	}
}

// stepViewRedisKey returns the Redis key for a funnel step view counter.
func stepViewRedisKey(slug string, stepIndex int) string {
	return fmt.Sprintf("mf:funnel:%s:step:%d", slug, stepIndex)
}

type stepViewRequest struct {
	StepIndex int `json:"step_index"`
	// Variant is the A/B version ("a" or "b") the visitor sees (Sprint 7 #53).
	Variant string `json:"variant"`
	// The ad click that brought the visitor, with the first step only (adconversions.ReportVisit).
	Fbclid string `json:"fbclid"`
	Ttclid string `json:"ttclid"`
}

// variantViewKey counts first-step views of one A/B version.
func variantViewKey(slug, variant string) string {
	return fmt.Sprintf("mf:funnel:%s:ab:%s:views", slug, variant)
}

// RecordStepView handles POST /api/v1/public/funnels/{slug}/step-view.
// Public, no auth, rate-limited at the ingress layer. Increments a Redis
// counter for the given funnel slug + step index.
// @Summary Record a funnel step view
// @Description Increments the view counter for a specific funnel step (public, no auth)
// @Tags Public
// @Accept json
// @Produce json
// @Param slug path string true "Funnel slug"
// @Param request body stepViewRequest true "Step view data"
// @Success 204
// @Failure 400 {object} httpapi.ErrorResponse
// @Router /public/funnels/{slug}/step-view [post]
func (h *AnalyticsHandler) RecordStepView(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if !ValidSlug(slug) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_slug", "slug is required", nil)
		return
	}

	var req stepViewRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid JSON body", nil)
		return
	}
	if req.StepIndex < 0 || req.StepIndex > 50 {
		httpapi.Error(w, http.StatusBadRequest, "invalid_step", "step_index must be 0-50", nil)
		return
	}

	// Only a published funnel is counted: an unknown slug writes nothing, so nobody can grow Redis
	// with made-up slugs (OWASP review 2026-11-18). The visitor gets the same 204 either way.
	if !h.published(r.Context(), slug) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	key := stepViewRedisKey(slug, req.StepIndex)
	h.count(r.Context(), key)
	if v := NormalVariant(req.Variant); v != "" && req.StepIndex == 0 {
		h.count(r.Context(), variantViewKey(slug, v))
	}
	if req.StepIndex == 0 && (req.Fbclid != "" || req.Ttclid != "") {
		h.reportVisit(r, slug, adconversions.Click{Fbclid: strings.TrimSpace(req.Fbclid), Ttclid: strings.TrimSpace(req.Ttclid), Page: "/f/" + slug})
	}

	w.WriteHeader(http.StatusNoContent)
}

// maxClickID is the longest ad click id taken from the public page.
const maxClickID = 1024

// reportVisit tells the ad platform whose click it was that the funnel's page opened.
func (h *AnalyticsHandler) reportVisit(r *http.Request, slug string, c adconversions.Click) {
	if h.db == nil || len(c.Fbclid) > maxClickID || len(c.Ttclid) > maxClickID {
		return
	}
	f, err := h.db.Funnel.Query().Where(funnel.Slug(slug), funnel.Status("published")).Select(funnel.FieldID, funnel.FieldTenantID).First(r.Context())
	if err == nil {
		_, err = adconversions.ReportVisit(r.Context(), h.db, f.TenantID, r.Header, c)
	}
	if err != nil && !ent.IsNotFound(err) {
		h.logger.Warn("ad visit not queued", zap.String("slug", slug), zap.Error(err))
	}
}

// Step-view counters are running totals; each view renews the TTL, so the counts of a funnel in use
// never expire and those of a funnel nobody visits for stepViewTTL go.
const (
	stepViewTTL      = 400 * 24 * time.Hour
	publishedTTL     = 5 * time.Minute
	publishedYes     = "1"
	publishedNo      = "0"
	publishedKeyBase = "mf:funnel:published:"
)

// count adds one view and renews the counter's TTL. Analytics failures never break the visitor UX.
func (h *AnalyticsHandler) count(ctx context.Context, key string) {
	pipe := h.redis.TxPipeline()
	pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, stepViewTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		h.logger.Warn("redis incr failed for step view", zap.String("key", key), zap.Error(err))
	}
}

// published reports whether some tenant has a published funnel with this slug. The answer is
// cached for publishedTTL so a burst of views costs one query; without a database every slug is
// refused.
func (h *AnalyticsHandler) published(ctx context.Context, slug string) bool {
	cacheKey := publishedKeyBase + slug
	if v, err := h.redis.Get(ctx, cacheKey).Result(); err == nil {
		return v == publishedYes
	}
	if h.db == nil {
		return false
	}
	ok, err := h.db.Funnel.Query().Where(funnel.Slug(slug), funnel.Status("published")).Exist(ctx)
	if err != nil {
		h.logger.Warn("funnel lookup failed for step view", zap.String("slug", slug), zap.Error(err))
		return false
	}
	val := publishedNo
	if ok {
		val = publishedYes
	}
	_ = h.redis.Set(ctx, cacheKey, val, publishedTTL).Err()
	return ok
}

// GetAnalytics handles GET /api/v1/funnels/{id}/analytics.
// Returns per-step view counts and lead submission count for the funnel,
// along with drop-off between consecutive steps.
// @Summary Funnel step drop-off analytics
// @Description Returns view counts per step and drop-off between steps
// @Tags Funnels
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Funnel UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /funnels/{id}/analytics [get]
func (h *AnalyticsHandler) GetAnalytics(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	funnelID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid funnel ID", nil)
		return
	}

	f, err := h.service.Get(r.Context(), tenantID, funnelID)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "funnel not found", nil)
		return
	}

	// Determine the number of steps from the funnel's steps JSON.
	numSteps := len(f.Steps)
	if numSteps == 0 {
		numSteps = 1 // at least one "page"
	}

	ctx := r.Context()
	steps := make([]map[string]any, 0, numSteps)
	for i := 0; i < numSteps; i++ {
		views := getStepViews(ctx, h.redis, f.Slug, i)
		step := map[string]any{
			"step_index": i,
			"views":      views,
		}
		if i > 0 {
			prevViews := getStepViews(ctx, h.redis, f.Slug, i-1)
			dropoff := int64(0)
			if prevViews > 0 {
				dropoff = prevViews - views
			}
			step["dropoff"] = dropoff
			dropoffRate := 0.0
			if prevViews > 0 {
				dropoffRate = float64(dropoff) / float64(prevViews) * 100
			}
			step["dropoff_rate"] = dropoffRate
		}
		steps = append(steps, step)
	}

	// Lead submission count for this funnel.
	leadCount, _ := h.db.Lead.Query().
		Where(
			lead.TenantIDEQ(tenantID),
			lead.FunnelIDEQ(funnelID),
		).Count(ctx)

	out := map[string]any{
		"funnel_id":        funnelID,
		"slug":             f.Slug,
		"total_steps":      numSteps,
		"steps":            steps,
		"lead_submissions": leadCount,
	}
	// A/B comparison (Sprint 7 #53): first-step views and leads of each version.
	if _, ok := f.Metadata[MetaABTest].(map[string]any); ok {
		ab := map[string]any{"enabled": ReadABTest(f.Metadata).Enabled}
		for _, v := range []string{"a", "b"} {
			views, _ := h.redis.Get(ctx, variantViewKey(f.Slug, v)).Int64()
			leads, _ := h.db.Lead.Query().Where(
				lead.TenantIDEQ(tenantID), lead.FunnelIDEQ(funnelID),
				func(s *sql.Selector) { s.Where(sqljson.ValueEQ(lead.FieldMetadata, v, sqljson.Path("funnel_variant"))) },
			).Count(ctx)
			rate := 0.0
			if views > 0 {
				rate = float64(leads) / float64(views) * 100
			}
			ab[v] = map[string]any{"views": views, "leads": leads, "conversion_rate": rate}
		}
		out["ab_test"] = ab
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// getStepViews reads the step view counter from Redis.
func getStepViews(ctx context.Context, rdb *redis.Client, slug string, stepIndex int) int64 {
	key := stepViewRedisKey(slug, stepIndex)
	val, err := rdb.Get(ctx, key).Result()
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(val, 10, 64)
	return n
}
