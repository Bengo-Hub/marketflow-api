package videoshare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Bengo-Hub/pagination"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Handler serves /api/v1/creative/shares.
type Handler struct {
	Svc *Service
	// CanManage gates every change (asking, offering, codes, answers, revoking): the business's
	// MarketFlow admins (the write gate checks it too); nil allows every signed-in user.
	CanManage func(ctx context.Context, tenantID uuid.UUID) bool
	Logger    *zap.Logger
}

func tenantOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return uuid.Nil, false
	}
	return id, true
}

func (h *Handler) admin(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return uuid.Nil, false
	}
	if h.CanManage != nil && !h.CanManage(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only an admin of the business can share videos or answer share requests", nil)
		return uuid.Nil, false
	}
	return tid, true
}

func idParam(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid id", nil)
		return uuid.Nil, false
	}
	return id, true
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	if r.ContentLength == 0 {
		return true
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(into); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return false
	}
	return true
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotAvailable):
		httpapi.Error(w, http.StatusNotFound, "not_available", ErrNotAvailable.Error(), nil)
	case errors.Is(err, ErrNoType):
		httpapi.Error(w, http.StatusConflict, "business_type_needed", ErrNoType.Error(), nil)
	case errors.Is(err, ErrOff):
		httpapi.Error(w, http.StatusForbidden, "sharing_off", ErrOff.Error(), nil)
	case errors.Is(err, ErrRateLimited):
		httpapi.Error(w, http.StatusTooManyRequests, "rate_limited", ErrRateLimited.Error(), nil)
	case errors.Is(err, ErrTooPending):
		httpapi.Error(w, http.StatusTooManyRequests, "too_many_pending", ErrTooPending.Error(), nil)
	case errors.Is(err, ErrWrongSide):
		httpapi.Error(w, http.StatusForbidden, "wrong_side", ErrWrongSide.Error(), nil)
	case errors.Is(err, ErrInvalid):
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
	case errors.Is(err, ErrConflict):
		httpapi.Error(w, http.StatusConflict, "conflict", err.Error(), nil)
	case ent.IsNotFound(err):
		httpapi.Error(w, http.StatusNotFound, "not_found", "not found", nil)
	default:
		if h.Logger != nil {
			h.Logger.Error("video share request failed", zap.Error(err))
		}
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "something went wrong", nil)
	}
}

func (h *Handler) one(w http.ResponseWriter, r *http.Request, tid uuid.UUID, sh *ent.CreativeShare, status int) {
	v, err := h.Svc.ViewOf(r.Context(), tid, sh)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, status, v)
}

// List handles GET /api/v1/creative/shares?side=received|given&state=live|past|all.
// @Summary Video shares: received (shared with you) or given (your videos)
// @Description received lists the videos other businesses share with yours and their offers; given lists your own shares, the requests you answer and your share codes. Live (waiting, shared, open) by default.
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param side query string false "received (default) or given"
// @Param state query string false "live (default), past or all"
// @Param status query string false "One share status (pending, active, open, ...)"
// @Param q query string false "The other business's name or a share code"
// @Param page query int false "Page, from 1"
// @Param limit query int false "Page size"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /creative/shares [get]
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	qs := r.URL.Query()
	side := SideTarget
	if q := qs.Get("side"); q == "given" || q == SideSource {
		side = SideSource
	}
	pg := pagination.Parse(r)
	out, total, err := h.Svc.ListPage(r.Context(), tid, side, qs.Get("state"),
		ShareFilter{Status: strings.TrimSpace(qs.Get("status")), Q: qs.Get("q")}, pg.Limit, pg.Offset)
	if err != nil {
		h.fail(w, err)
		return
	}
	if out == nil {
		out = []View{}
	}
	p := h.Svc.Policy(r.Context(), tid)
	page := pagination.NewResponse(out, total, pg)
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": page.Data, "total": page.Total, "limit": page.Limit,
		"page": page.Page, "hasMore": page.HasMore, "enabled": p.Enabled})
}

// Get handles GET /api/v1/creative/shares/{id}.
// @Summary One video share the business is a party of
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Share UUID"
// @Success 200 {object} videoshare.View
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/shares/{id} [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	v, err := h.Svc.Get(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, v)
}

// Videos handles GET /api/v1/creative/shares/videos: the business's approved videos that can be
// shared (their files are still kept).
// @Summary Your approved videos that can be shared
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /creative/shares/videos [get]
func (h *Handler) Videos(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	out, err := h.Svc.Shareable(r.Context(), tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// RequestInput is the body of POST /creative/shares/requests.
type RequestInput struct {
	// Business is the other business's username (as in its public page link) or a share code it gave.
	Business string `json:"business"`
	Note     string `json:"note,omitempty"`
}

// Request handles POST /api/v1/creative/shares/requests: an admin asks another business for a
// video. An unknown username or code answers the same 404 as a refusal.
// @Summary Ask another business for one of its approved videos
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body RequestInput true "Business username or share code, and a note"
// @Success 201 {object} videoshare.View
// @Failure 404 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/shares/requests [post]
func (h *Handler) Request(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.admin(w, r)
	if !ok {
		return
	}
	var in RequestInput
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Business) == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "name the business (its username) or enter its share code", nil)
		return
	}
	sh, err := h.Svc.Request(r.Context(), tid, in.Business, in.Note)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.one(w, r, tid, sh, http.StatusCreated)
}

// OfferInput is the body of POST /creative/shares/offers.
type OfferInput struct {
	VersionID string `json:"version_id"`
	Business  string `json:"business"`
	Note      string `json:"note,omitempty"`
}

// Offer handles POST /api/v1/creative/shares/offers: an admin offers one approved video to a
// business named by its username; that business's admin accepts or declines.
// @Summary Offer one of your approved videos to another business
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body OfferInput true "Video and business username"
// @Success 201 {object} videoshare.View
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/shares/offers [post]
func (h *Handler) Offer(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.admin(w, r)
	if !ok {
		return
	}
	var in OfferInput
	if !decode(w, r, &in) {
		return
	}
	vid, err := uuid.Parse(in.VersionID)
	if err != nil || strings.TrimSpace(in.Business) == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "version_id and business are required", nil)
		return
	}
	sh, err := h.Svc.Offer(r.Context(), tid, vid, in.Business, in.Note)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.one(w, r, tid, sh, http.StatusCreated)
}

// CodeInput is the body of POST /creative/shares/codes.
type CodeInput struct {
	VersionID string `json:"version_id"`
}

// Code handles POST /api/v1/creative/shares/codes: a share code for one approved video, to give
// to another business; each request made with it still needs the admin's approval.
// @Summary Make a share code for one of your approved videos
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body CodeInput true "Video"
// @Success 201 {object} videoshare.View
// @Security bearerAuth
// @Router /creative/shares/codes [post]
func (h *Handler) Code(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.admin(w, r)
	if !ok {
		return
	}
	var in CodeInput
	if !decode(w, r, &in) {
		return
	}
	vid, err := uuid.Parse(in.VersionID)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "version_id is required", nil)
		return
	}
	sh, err := h.Svc.MakeCode(r.Context(), tid, vid)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.one(w, r, tid, sh, http.StatusCreated)
}

// ApproveInput is the body of POST /creative/shares/{id}/approve.
type ApproveInput struct {
	// VersionID is the video to share, for a request that named the business only.
	VersionID string `json:"version_id,omitempty"`
}

// Approve handles POST /api/v1/creative/shares/{id}/approve: the deciding business says yes (the
// source to a request, the target to an offer).
// @Summary Approve a video share request (or accept an offer)
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Share UUID"
// @Param request body ApproveInput false "The video, for a request by username"
// @Success 200 {object} videoshare.View
// @Failure 403 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/shares/{id}/approve [post]
func (h *Handler) Approve(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.admin(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in ApproveInput
	if !decode(w, r, &in) {
		return
	}
	var vid *uuid.UUID
	if in.VersionID != "" {
		v, err := uuid.Parse(in.VersionID)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "invalid version_id", nil)
			return
		}
		vid = &v
	}
	sh, err := h.Svc.Approve(r.Context(), tid, id, vid)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.one(w, r, tid, sh, http.StatusOK)
}

// Decline handles POST /api/v1/creative/shares/{id}/decline.
// @Summary Decline a video share request or offer
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Share UUID"
// @Success 200 {object} videoshare.View
// @Security bearerAuth
// @Router /creative/shares/{id}/decline [post]
func (h *Handler) Decline(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.admin(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	sh, err := h.Svc.Decline(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.one(w, r, tid, sh, http.StatusOK)
}

// Revoke handles POST /api/v1/creative/shares/{id}/revoke: either business stops a share (posts
// not started are cancelled, published posts stay), withdraws a waiting request or closes a code.
// @Summary Stop a video share, withdraw a request or close a share code
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Share UUID"
// @Success 200 {object} videoshare.View
// @Security bearerAuth
// @Router /creative/shares/{id}/revoke [post]
func (h *Handler) Revoke(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.admin(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	sh, err := h.Svc.Revoke(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.one(w, r, tid, sh, http.StatusOK)
}
