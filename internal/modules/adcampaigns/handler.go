package adcampaigns

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Handler serves /api/v1/ads/campaigns.
type Handler struct {
	svc    *Service
	logger *zap.Logger
}

func NewHandler(svc *Service, logger *zap.Logger) *Handler {
	return &Handler{svc: svc, logger: logger.Named("adcampaigns.handler")}
}

// endBudget bounds ending or deleting one campaign on its platform. The ingress waits 60 s.
const endBudget = 45 * time.Second

// Service is the handler's service (wiring: budget approvals from the optimiser's routes and the
// worker).
func (h *Handler) Service() *Service { return h.svc }

func tenantOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return uuid.Nil, false
	}
	return id, true
}

// List handles GET /api/v1/ads/campaigns?days=30&refresh=1: every campaign of the connected ad
// accounts merged with MarketFlow's records. Platform reads are reused for cache_minutes; refresh
// reads again (at most once a minute per business).
// @Summary All campaigns
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param days query int false "7, 14, 30 or 90"
// @Param refresh query bool false "Read the platforms again now"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/campaigns [get]
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	if refresh && !sharedcache.ClaimPeriod(r.Context(), "mf:adcamp-refresh:"+tid.String(), time.Minute) {
		refresh = false // a refresh a minute is plenty
	}
	res, err := h.svc.List(r.Context(), tid, days, refresh)
	if err != nil {
		h.logger.Error("campaigns list", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "list_failed", "could not read the campaigns", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, res)
}

// Get handles GET /api/v1/ads/campaigns/{platform}/{account}/{external}?days=30: one platform
// campaign and its results per day.
// @Summary One platform campaign
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/campaigns/{platform}/{account}/{external} [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	d, err := h.svc.Get(r.Context(), tid, chi.URLParam(r, "platform"), chi.URLParam(r, "account"), chi.URLParam(r, "external"), days)
	if errors.Is(err, ErrNoAccount) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "campaign not found", nil)
		return
	}
	var unread *UnreadableError
	if errors.As(err, &unread) {
		httpapi.Error(w, http.StatusFailedDependency, "account_unreadable", unread.Reason, nil)
		return
	}
	if err != nil {
		h.logger.Error("campaign detail", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "read_failed", "could not read the campaign", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, d)
}

// Pause and Resume handle POST /api/v1/ads/campaigns/{platform}/{account}/{external}/pause|resume
// (admins only, rbac adminAction; owner 2026-11-29: every campaign of a connected account).
// @Summary Pause or resume a platform campaign
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/campaigns/{platform}/{account}/{external}/pause [post]
func (h *Handler) Pause(w http.ResponseWriter, r *http.Request)  { h.setActive(w, r, false) }
func (h *Handler) Resume(w http.ResponseWriter, r *http.Request) { h.setActive(w, r, true) }

// EndRequest names the campaign for the audit record (optional).
type EndRequest struct {
	Name string `json:"name"`
	// Delete removes the campaign on the platform (Meta DELETE instead of archive; Google and
	// TikTok already remove it) and MarketFlow's own record of it, its leads kept and unlinked
	// (owner, 2026-12-08: "campaigns can be deleted on meta too not just locally").
	Delete bool `json:"delete"`
}

// End handles POST /api/v1/ads/campaigns/{platform}/{account}/{external}/end: the campaign stops
// for good on its platform (Google remove, Meta archive, TikTok delete; none can be undone),
// MarketFlow's record of it is completed and the end is audit logged. Owners and admins only
// (rbac adminAction).
// @Summary End a platform campaign for good
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param platform path string true "google, meta or tiktok"
// @Param account path string true "Connected account id"
// @Param external path string true "Platform campaign id"
// @Param request body EndRequest false "Campaign name for the record"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Failure 502 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads/campaigns/{platform}/{account}/{external}/end [post]
func (h *Handler) End(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in EndRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
			return
		}
	}
	name := strings.TrimSpace(in.Name)
	if len(name) > 200 {
		name = name[:200]
	}
	// Proving a delete on Meta takes up to 15 s (its reads lag), longer than the server's write
	// timeout: on 2026-12-28 nine of ten answers were cut off as 502 while the work went on. It also
	// finishes when the page is closed, so what happened is always recorded.
	httpapi.AllowLongWork(w, endBudget+10*time.Second)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), endBudget)
	defer cancel()
	err := h.svc.End(ctx, tid, chi.URLParam(r, "platform"), chi.URLParam(r, "account"), chi.URLParam(r, "external"), name, actorOf(r), in.Delete)
	var kept *KeptError
	switch {
	case errors.Is(err, ErrNoAccount):
		httpapi.Error(w, http.StatusNotFound, "not_found", "campaign not found", nil)
	case errors.As(err, &kept):
		// The platform refused: the answer says so in its own words, never "deleted".
		status := kept.Status
		if kept.Asked {
			status = StatusDeleting
		}
		httpapi.JSON(w, http.StatusOK, map[string]any{"status": status, "kept": true, "asked": kept.Asked,
			"paused_instead": kept.Status == StatusPaused, "message": kept.Error(), "reason": kept.Reason})
	case err != nil:
		h.logger.Warn("campaign end", zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "the platform did not end the campaign: "+safeErr(err), nil)
	default:
		if in.Delete {
			httpapi.JSON(w, http.StatusOK, map[string]any{"status": "deleted"})
			return
		}
		httpapi.JSON(w, http.StatusOK, map[string]any{"status": StatusCompleted})
	}
}

// GetBudget handles GET /api/v1/ads/campaigns/{platform}/{account}/{external}/budget: the
// campaign's daily budget, total limit (and who holds it), spend so far, end date, what can be
// changed from MarketFlow and the recent budget changes (pending ones first to approve).
// @Summary A running campaign's budget, total limit and end date
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param platform path string true "google, meta or tiktok"
// @Param account path string true "Connected account id"
// @Param external path string true "Platform campaign id"
// @Success 200 {object} BudgetView
// @Security bearerAuth
// @Router /ads/campaigns/{platform}/{account}/{external}/budget [get]
func (h *Handler) GetBudget(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	v, err := h.svc.GetBudget(r.Context(), tid, chi.URLParam(r, "platform"), chi.URLParam(r, "account"), chi.URLParam(r, "external"))
	if err != nil {
		h.budgetFail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, v)
}

// BudgetRequest is a change to a running campaign's budget; a field left out stays as it is.
type BudgetRequest struct {
	BudgetChange
	// CampaignName is the name the page shows, kept on the change's record.
	CampaignName string `json:"campaign_name,omitempty"`
}

// ChangeBudget handles POST /api/v1/ads/campaigns/{platform}/{account}/{external}/budget
// {daily?, cap?, end_date?} (admins, rbac adminAction): what lowers spend applies at once with
// Undo; what can raise it waits for an approving user (POST /ads-setup/optimise/{id}/approve or a
// WhatsApp reply) and never goes over the Run ads cap. cap 0 removes the limit, end_date ""
// removes the end date.
// @Summary Change a running campaign's daily budget, total limit or end date
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param platform path string true "google, meta or tiktok"
// @Param account path string true "Connected account id"
// @Param external path string true "Platform campaign id"
// @Param body body BudgetRequest true "The change"
// @Success 200 {object} ChangeResult
// @Failure 422 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/campaigns/{platform}/{account}/{external}/budget [post]
func (h *Handler) ChangeBudget(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var req BudgetRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	res, err := h.svc.ChangeBudget(context.WithoutCancel(r.Context()), tid, chi.URLParam(r, "platform"), chi.URLParam(r, "account"),
		chi.URLParam(r, "external"), strings.TrimSpace(req.CampaignName), req.BudgetChange, actorOf(r))
	if err != nil {
		h.budgetFail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, res)
}

// actorOf names the signed-in person for the record (their email).
func actorOf(r *http.Request) string {
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil && !c.IsService {
		return c.Email
	}
	return ""
}

// BudgetFail writes a budget error (shared with the optimiser's Approve, Dismiss and Undo).
func BudgetFail(w http.ResponseWriter, logger *zap.Logger, err error) {
	var be *BudgetError
	switch {
	case errors.As(err, &be):
		status := http.StatusUnprocessableEntity
		if be.Code == "over_run_ads_cap" || be.Code == "rate_missing" || be.Code == "guided" {
			status = http.StatusConflict
		}
		httpapi.Error(w, status, be.Code, be.Error(), map[string]any{"problems": be.Problems})
	case errors.Is(err, ErrNoAccount):
		httpapi.Error(w, http.StatusNotFound, "not_found", "campaign not found", nil)
	case errors.Is(err, ErrNoBudget), errors.Is(err, ErrNotNow):
		httpapi.Error(w, http.StatusConflict, "not_now", err.Error(), nil)
	default:
		logger.Warn("campaign budget", zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "the platform did not accept it: "+safeErr(err), nil)
	}
}

func (h *Handler) budgetFail(w http.ResponseWriter, err error) { BudgetFail(w, h.logger, err) }

func (h *Handler) setActive(w http.ResponseWriter, r *http.Request, active bool) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	err := h.svc.SetActive(r.Context(), tid, chi.URLParam(r, "platform"), chi.URLParam(r, "account"), chi.URLParam(r, "external"), active)
	switch {
	case errors.Is(err, ErrNoAccount):
		httpapi.Error(w, http.StatusNotFound, "not_found", "campaign not found", nil)
	case errors.Is(err, ErrLaunchFailed), errors.Is(err, ErrLaunching):
		httpapi.Error(w, http.StatusConflict, "launch_unfinished", err.Error(), nil)
	case err != nil:
		h.logger.Warn("campaign status", zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "the platform did not accept the change: "+err.Error(), nil)
	default:
		state := "paused"
		if active {
			state = "active"
		}
		httpapi.JSON(w, http.StatusOK, map[string]any{"status": state})
	}
}
