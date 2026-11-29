package adcampaigns

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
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

func (h *Handler) setActive(w http.ResponseWriter, r *http.Request, active bool) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	err := h.svc.SetActive(r.Context(), tid, chi.URLParam(r, "platform"), chi.URLParam(r, "account"), chi.URLParam(r, "external"), active)
	switch {
	case errors.Is(err, ErrNoAccount):
		httpapi.Error(w, http.StatusNotFound, "not_found", "campaign not found", nil)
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
