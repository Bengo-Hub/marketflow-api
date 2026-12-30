package creative

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Bengo-Hub/pagination"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Handler serves the Creative Studio routes.
type Handler struct {
	svc       *Service
	reviews   *Reviews
	offerings *Offerings
	logger    *zap.Logger
	// canApprove gates approval (gate G5: who may approve an ad); nil allows
	// every signed-in tenant user.
	canApprove func(ctx context.Context, tenantID uuid.UUID) bool
	// jobs settles the media jobs (motion posters, video ads) marketflow-ai pushes.
	jobs *Renderer
	// postKit prepares posts (post_kit.go); nil leaves the post preset route off.
	postKit *PostKit
	// AfterUse starts an approved video's removal countdown once it is downloaded; nil skips it.
	AfterUse *AfterUse
	// EndShares ends the video shares of an ad's versions when the ad is deleted for good, with a
	// notice to both businesses (videoshare.Service.EndForVersions); nil skips it.
	EndShares func(ctx context.Context, source uuid.UUID, versionIDs []uuid.UUID, reason string) int
	// Assets gathers a brief's picture candidates for the picker (asset_candidates.go); nil
	// answers 503.
	Assets *AssetFinder
}

// AssetCandidates handles GET /api/v1/creative/briefs/{id}/assets: the pictures a poster or video
// of this brief can use, gathered for the owner, best first, the first few marked preselected.
// @Summary Picture candidates for a brief
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Success 200 {object} AssetCandidates
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/assets [get]
func (h *Handler) AssetCandidates(w http.ResponseWriter, r *http.Request) {
	h.assets(w, r, false)
}

// FindMoreAssets handles POST /api/v1/creative/briefs/{id}/assets/find: reads the offering's own
// page and the business's website once, keeps the new pictures as brand pictures and answers the
// refreshed candidates.
// @Summary Find more pictures for a brief
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Success 200 {object} AssetCandidates
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/assets/find [post]
func (h *Handler) FindMoreAssets(w http.ResponseWriter, r *http.Request) {
	h.assets(w, r, true)
}

// generateAssetsRequest is the body of POST .../assets/generate.
type generateAssetsRequest struct {
	// For is the kind of ad: "poster" (default) or "video"; it decides how many pictures it needs.
	For string `json:"for"`
	// Count is how many the Studio thinks are needed; only ever a cap, the server counts again.
	Count int `json:"count"`
	// Prompt is the owner's optional hint ("show a mother and child").
	Prompt string `json:"prompt"`
}

// GenerateAssets handles POST /api/v1/creative/briefs/{id}/assets/generate: starts making the
// pictures the ad still needs with AI (asset_ai.go) and answers the candidates at once with the job
// running (202); the Studio reads GET .../assets again until ai_job is done. Paid AI work: the
// plan must include it and paid credits must cover it (gating exempt people and the platform
// tenant pass).
// @Summary Make pictures with AI for a brief
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Param body body generateAssetsRequest false "What the pictures are for"
// @Success 202 {object} AssetCandidates
// @Failure 402 {object} httpapi.ErrorResponse
// @Failure 403 {object} httpapi.ErrorResponse
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/assets/generate [post]
func (h *Handler) GenerateAssets(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.Assets == nil || h.Assets.ai == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "ai_pictures_unavailable", ErrAIPicturesUnavailable.Error(), nil)
		return
	}
	var req generateAssetsRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
			return
		}
	}
	// Free stock photos are tried first and need neither the plan feature nor credits; AI pictures
	// fill what stock leaves only when both allow. Without stock, a refused AI gate is the answer.
	aiErr := h.svc.CheckVideoFeature(r.Context(), tid, FeatureAIPictures)
	if aiErr == nil {
		aiErr = h.svc.checkCredits(r.Context(), tid)
	}
	if aiErr != nil && !h.Assets.hasStock() {
		h.fail(w, aiErr)
		return
	}
	out, err := h.Assets.Generate(r.Context(), tid, id, req.For, req.Count, req.Prompt, aiErr == nil)
	if err != nil {
		if errors.Is(err, ErrAIPicturesUnavailable) {
			httpapi.Error(w, http.StatusServiceUnavailable, "ai_pictures_unavailable", err.Error(), nil)
			return
		}
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, out)
}

func (h *Handler) assets(w http.ResponseWriter, r *http.Request, findMore bool) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.Assets == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "assets_unavailable", "pictures cannot be gathered right now", nil)
		return
	}
	var out AssetCandidates
	var err error
	if findMore {
		out, err = h.Assets.FindMore(r.Context(), tid, id)
	} else {
		out, err = h.Assets.Candidates(r.Context(), tid, id)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	// Short clips the owner uploaded from a device join as clip tiles (clip_upload.go).
	out.Candidates = append(out.Candidates, h.svc.DeviceClipCandidates(r.Context(), tid)...)
	out.Shared = sharedCandidates(SharedPool(r.Context(), h.svc.db))
	httpapi.JSON(w, http.StatusOK, out)
}

// Downloaded handles POST /api/v1/creative/assets/{id}/downloaded: the client downloaded an
// approved video, which starts its 48-hour removal countdown (owner, 2026-11-10) once nothing
// else needs it; the admins are emailed the link and the removal time.
// @Summary Record that a video was downloaded
// @Tags Creative
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Asset UUID"
// @Success 204
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/assets/{id}/downloaded [post]
func (h *Handler) Downloaded(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.AfterUse != nil {
		if err := h.AfterUse.MarkDownloaded(r.Context(), tid, id); err != nil {
			h.fail(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// WithJobs turns on the media job callback; r needs only the database here.
func (h *Handler) WithJobs(r *Renderer) *Handler {
	h.jobs = r
	if r != nil && h.svc != nil {
		r.WithSceneRender(h.svc)
	}
	return h
}

// WithSceneRender renders a confirmed scene change through s once its new still is drawn. Every
// process that settles storyboards binds it, the API's job callback and the worker's poll: on
// 2026-12-06 only the API did, so a change settled by the worker was drawn and never rendered.
// s must carry the Studio's gates (plan feature, daily cap).
func (r *Renderer) WithSceneRender(s *Service) *Renderer {
	if s != nil {
		r.sceneChanged = s.renderChangedScene
	}
	return r
}

// ApprovalRoles are the tenant roles that may approve an ad: the admin and the
// business owner. Viewers may look and share review links, not approve.
var ApprovalRoles = []string{"marketflow_admin", "fbo_owner"}

// WithApprover sets who may approve; see ApprovalRoles.
func (h *Handler) WithApprover(check func(ctx context.Context, tenantID uuid.UUID) bool) *Handler {
	h.canApprove = check
	return h
}

// NewHandler builds the handler. offerings may be nil (the picker answers 503).
func NewHandler(svc *Service, reviews *Reviews, offerings *Offerings, logger *zap.Logger) *Handler {
	return &Handler{svc: svc, reviews: reviews, offerings: offerings, logger: logger.Named("creative.handler")}
}

// SearchOfferings handles GET /api/v1/creative/offerings?q=: sellable items from
// the tenant's catalogue for a brief's offering. 503 when the catalogue is not
// reachable; the UI then lets the user describe the offering as free text.
// @Summary Search the tenant's catalogue for a brief's offering
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param q query string false "Name or SKU"
// @Success 200 {object} map[string]interface{}
// @Failure 503 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/offerings [get]
func (h *Handler) SearchOfferings(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	items, err := h.offerings.Search(r.Context(), tid, r.URL.Query().Get("q"), 20)
	if err != nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "catalogue_unavailable", err.Error(), nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": items})
}

func tenantOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return uuid.Nil, false
	}
	return id, true
}

func idParam(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid id", nil)
		return uuid.Nil, false
	}
	return id, true
}

// userOf is the signed-in user, when the token's subject is a UUID.
func userOf(r *http.Request) *uuid.UUID {
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil {
		if id, err := uuid.Parse(c.Subject); err == nil {
			return &id
		}
	}
	return nil
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	if compliance.Write(w, err) { // 409 compliance_review or 503 compliance_unavailable
		return
	}
	var le *library.LimitError
	switch {
	case errors.As(err, &le):
		httpapi.Error(w, http.StatusConflict, "limit_reached", le.Error(), le.Details())
	case ent.IsNotFound(err):
		httpapi.Error(w, http.StatusNotFound, "not_found", "not found", nil)
	case errors.Is(err, ErrPPBApprovalRequired):
		writePPBRequired(w, err) // 409 ppb_approval_required (ppb_approval.go)
	case errors.Is(err, ErrNotInPlan):
		writeNotInPlan(w, err) // 403 feature_not_in_plan (plan_gate.go)
	case errors.Is(err, ErrRemixLimit):
		writeRemixLimit(w, err) // 402 usage_limit_exceeded (studio_gate.go)
	case errors.Is(err, ErrCreditsExhausted):
		writeCreditsExhausted(w) // 402 credits_exhausted (credits_gate.go)
	case errors.Is(err, ErrInvalid):
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
	case errors.Is(err, ErrFilesUnavailable):
		httpapi.Error(w, http.StatusServiceUnavailable, "files_unavailable", err.Error(), nil)
	case errors.Is(err, ErrConflict):
		httpapi.Error(w, http.StatusConflict, "conflict", err.Error(), nil)
	case errors.Is(err, ErrDraftLimit):
		httpapi.Error(w, http.StatusTooManyRequests, "draft_limit", "too many drafts are waiting; approve or discard some first", nil)
	case errors.Is(err, ErrDailyCap):
		httpapi.Error(w, http.StatusTooManyRequests, "daily_render_limit", "today's poster limit is reached; text edits still work, new posters again tomorrow", nil)
	default:
		h.logger.Error("creative request failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "something went wrong", nil)
	}
}

// ListBriefs handles GET /api/v1/creative/briefs.
// @Summary List creative briefs
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param status query string false "active (default), archived or all"
// @Param q query string false "Words in the ad's title or its product's name"
// @Param objective query string false "The ad's goal"
// @Param language query string false "en or sw"
// @Param source query string false "promotion, catalogue or typed"
// @Param from query string false "Updated on or after (YYYY-MM-DD)"
// @Param to query string false "Updated on or before (YYYY-MM-DD)"
// @Param limit query int false "Page size"
// @Param page query int false "Page, from 1 (or use offset)"
// @Param offset query int false "Rows to skip, when page is not given"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /creative/briefs [get]
func (h *Handler) ListBriefs(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	p := pagination.Parse(r)
	rows, total, err := h.svc.ListBriefsFiltered(r.Context(), tid, BriefFilterFrom(r.URL.Query()), p.Limit, p.Offset)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, pagination.NewResponse(rows, total, p))
}

// CreateBrief handles POST /api/v1/creative/briefs.
// @Summary Create a creative brief
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body BriefInput true "Brief"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs [post]
func (h *Handler) CreateBrief(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in BriefInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	// A person may set only the allowlisted metadata keys; system keys come from services.
	guardBriefMetadata(r, &in, false)
	b, err := h.svc.CreateBrief(r.Context(), tid, briefCreator(r, in.Metadata), in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, b)
}

// GetBrief handles GET /api/v1/creative/briefs/{id}: the brief with its latest
// 50 versions and their files.
// @Summary Get a creative brief with its versions
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id} [get]
func (h *Handler) GetBrief(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	b, err := h.svc.GetBrief(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, b)
}

// UpdateBrief handles PUT /api/v1/creative/briefs/{id}.
// @Summary Update a creative brief
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Param request body BriefInput true "Fields to change"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id} [put]
func (h *Handler) UpdateBrief(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in BriefInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	// A person's metadata is cut to the allowlist and merged, so system keys are never forged or wiped.
	guardBriefMetadata(r, &in, true)
	b, err := h.svc.UpdateBrief(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, b)
}

// LeadPage handles POST /api/v1/creative/briefs/{id}/lead-page: gives an ad made before every ad
// got a lead page its own published page. An ad that has one is returned unchanged.
// @Summary Create the lead page for an existing ad
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief id"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /creative/briefs/{id}/lead-page [post]
func (h *Handler) LeadPage(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	b, err := h.svc.EnsureLeadFunnel(r.Context(), tid, id)
	if errors.Is(err, ErrNoLeadFunnels) {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "lead pages are not available right now", nil)
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, b)
}

// CreateVersion handles POST /api/v1/creative/briefs/{id}/versions: queues a
// poster. The worker makes it in about a minute; poll GET /creative/versions/{id}.
// @Summary Queue a poster version of a brief
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Param request body VersionInput true "Poster request"
// @Success 202 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/versions [post]
func (h *Handler) CreateVersion(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in VersionInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	v, err := h.svc.CreateVersion(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// GetVersion handles GET /api/v1/creative/versions/{id}.
// @Summary Get a creative version with its files
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id} [get]
func (h *Handler) GetVersion(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	v, err := h.svc.GetVersion(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, v)
}

// Approve handles POST /api/v1/creative/versions/{id}/approve.
// @Summary Approve a draft: its files are kept and the brief's other drafts are superseded
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Param body body object false "{override_reason}: why the ad is right as it is, after a compliance_review answer with may_override"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse "conflict, or compliance_review with the findings and a rewrite"
// @Failure 503 {object} httpapi.ErrorResponse "compliance_unavailable: the words could not be read, try again"
// @Security bearerAuth
// @Router /creative/versions/{id}/approve [post]
func (h *Handler) Approve(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.canApprove != nil && !h.canApprove(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "approval_not_allowed", "only the business owner or an admin can approve an ad", nil)
		return
	}
	// The body is optional: most approvals have nothing to explain.
	var in struct {
		OverrideReason string `json:"override_reason"`
	}
	if err := httpapi.DecodeJSON(r, &in); err != nil && !errors.Is(err, io.EOF) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	compliance.Request(w)
	v, err := h.svc.ApproveWithReason(r.Context(), tid, id, userOf(r), in.OverrideReason)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, v)
}

// Discard handles POST /api/v1/creative/versions/{id}/discard.
// @Summary Discard a draft: the next hourly purge deletes its files
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Param forever query bool false "also delete the version and its files now (owner or admin); the last version deletes the ad"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/discard [post]
func (h *Handler) Discard(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	forever := r.URL.Query().Get("forever") == "true"
	if forever && h.canApprove != nil && !h.canApprove(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can delete a version permanently", nil)
		return
	}
	if !forever {
		v, err := h.svc.Discard(r.Context(), tid, id)
		if err != nil {
			h.fail(w, err)
			return
		}
		httpapi.JSON(w, http.StatusOK, v)
		return
	}
	// Delete for good (owner 2026-11-30, J5; 2026-12-07 for approved posters too): the version and
	// every file go now, unless a campaign or a post still uses it; the ad's last version takes the
	// ad with it. One path for posters and videos (Service.DeleteForever).
	v, err := h.svc.version(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	briefGone, err := h.svc.DeleteForever(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"status": "deleted", "brief_deleted": briefGone, "brief_id": v.BriefID.String()})
}

// Revise handles POST /api/v1/creative/versions/{id}/revise: a text-only
// revision over the same scene. Free; it is made in a few seconds.
// @Summary Revise a poster's words (free, same image)
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Source version UUID"
// @Param request body ReviseInput true "Words to change"
// @Success 202 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/revise [post]
func (h *Handler) Revise(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in ReviseInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	v, err := h.svc.Revise(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// CreateMotion handles POST /api/v1/creative/versions/{id}/motion: queues a
// motion poster of a finished poster. A clip takes a few minutes; the version
// turns ready when marketflow-ai reports it done.
// @Summary Make a motion poster (a short clip) of a finished poster
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Source poster version UUID"
// @Param request body MotionInput false "Motion, length and tier"
// @Success 202 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/motion [post]
func (h *Handler) CreateMotion(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in MotionInput
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
			return
		}
	}
	v, err := h.svc.CreateMotion(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// JobCallback handles the S2S POST /api/v1/internal/creative/jobs/{id}:
// marketflow-ai pushing a finished or failed media job (service key only).
// A 5xx makes it try again; a report for a settled version is a no-op 204.
func (h *Handler) JobCallback(w http.ResponseWriter, r *http.Request) {
	if h.jobs == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "media jobs are not handled here", nil)
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var job Job
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&job); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	if err := h.jobs.SettleJob(r.Context(), id, job); err != nil {
		if ent.IsNotFound(err) {
			httpapi.Error(w, http.StatusNotFound, "not_found", "no video version with this id", nil)
			return
		}
		h.logger.Error("job callback not recorded", zap.String("version_id", id.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "not recorded; try again", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// CreateVideoAd handles POST /api/v1/creative/briefs/{id}/video-ads: queues a
// template video ad's script (1 credit). The version turns script_ready in
// about a minute; the owner reviews and edits it, then asks for the render. A body with a
// script (one the Marketing Manager's team already wrote) starts at script_ready at once, with
// no script job and no script credit.
// @Summary Start a video ad: the script is written first, for review
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Param request body VideoAdInput false "Format, length, voice and the photos and clips to use"
// @Success 202 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/video-ads [post]
func (h *Handler) CreateVideoAd(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in VideoAdInput
	if r.ContentLength != 0 {
		// 64 KB: a script written by the Marketing Manager's team may come with the request.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
			return
		}
	}
	if !h.requireBrandImagesForTenant(w, r, tid) {
		return
	}
	v, err := h.svc.CreateVideoAd(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// UpdateScript handles PUT /api/v1/creative/versions/{id}/script: the owner's
// edits of a video ad script waiting for review, and the Sound panel's choices. Free.
// @Summary Edit a video ad's script and end card before rendering
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Video ad version UUID"
// @Param request body ScriptInput true "Script, end card and sound choices"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/script [put]
func (h *Handler) UpdateScript(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in ScriptInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	v, err := h.svc.UpdateScript(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, v)
}

// RenderVideoAd handles POST /api/v1/creative/versions/{id}/render: queues the
// paid render of a reviewed video ad script. A video takes a few minutes; the
// version turns ready with a video asset when marketflow-ai pushes it back.
// @Summary Render a reviewed video ad script
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Video ad version UUID"
// @Success 202 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/render [post]
func (h *Handler) RenderVideoAd(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if !h.requireBrandImages(w, r, tid) {
		return
	}
	compliance.Request(w)
	v, err := h.svc.RenderReviewed(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// RetryVideoAd handles POST /api/v1/creative/versions/{id}/retry: a failed video ad runs again
// from the step that failed (script or render), on the same version.
// @Summary Try a failed video ad again from the step that failed
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Video ad version UUID"
// @Success 202 {object} map[string]interface{}
// @Failure 402 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/retry [post]
func (h *Handler) RetryVideoAd(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if !h.requireBrandImages(w, r, tid) {
		return
	}
	v, err := h.svc.RetryVideoAd(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// Extend handles POST /api/v1/creative/versions/{id}/extend.
// @Summary Keep a draft for 7 days from when it was made (once)
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/extend [post]
func (h *Handler) Extend(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Extend(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, v)
}

// reviewLinkRequest sets how long a review link lasts.
type reviewLinkRequest struct {
	Hours int `json:"hours"`
}

// CreateReviewLink handles POST /api/v1/creative/versions/{id}/review-link.
// @Summary Make a review link for a draft (default 72 hours, max 7 days)
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Param request body reviewLinkRequest false "Lifetime in hours"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/review-link [post]
func (h *Handler) CreateReviewLink(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var req reviewLinkRequest
	if r.ContentLength > 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
			return
		}
	}
	token, exp, err := h.reviews.Link(r.Context(), tid, id, time.Duration(req.Hours)*time.Hour)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			httpapi.Error(w, http.StatusConflict, "conflict", "only a ready or approved version can be shared", nil)
			return
		}
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"path": "/r/" + token, "token": token, "expires_at": exp})
}

// RevokeReviewLinks handles DELETE /api/v1/creative/versions/{id}/review-link.
// @Summary Revoke every review link of a draft
// @Tags Creative
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Success 204
// @Security bearerAuth
// @Router /creative/versions/{id}/review-link [delete]
func (h *Handler) RevokeReviewLinks(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if err := h.reviews.Revoke(r.Context(), tid, id); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// OpenReview handles the public GET /r/{token}: a 302 to the draft's image.
// Every failure is the same 410 so a token reveals nothing.
func (h *Handler) OpenReview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	url, err := h.reviews.Open(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		http.Error(w, "This review link has expired or was turned off.", http.StatusGone)
		return
	}
	http.Redirect(w, r, url, http.StatusFound)
}

// DeleteBrief handles DELETE /api/v1/creative/briefs/{id}: an admin deletes an archived ad for
// good (owner 2026-11-19; 2026-11-30 approved versions too): every version, file and row goes at
// once. 409 when it is not archived or a running campaign or post still uses it.
// @Summary Delete an archived ad permanently
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief id"
// @Success 200 {object} map[string]string
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id} [delete]
func (h *Handler) DeleteBrief(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	// The ad's versions are read first: once it is deleted, its shares are ended by these ids.
	versions, _ := h.svc.versionIDs(r.Context(), tid, id)
	if err := h.svc.DeleteBrief(r.Context(), tid, id); err != nil {
		h.fail(w, err)
		return
	}
	if h.EndShares != nil && len(versions) > 0 {
		h.EndShares(r.Context(), tid, versions, "the business deleted the ad")
	}
	httpapi.JSON(w, http.StatusOK, map[string]string{"status": BriefDeleted})
}

// UsePickerForUnpickedAds makes video ads created without the picker (WhatsApp, the internal
// make-media path) start from the picker's own choice (AssetFinder.Preselected). Call it once
// Assets is set; without a finder nothing changes.
func (h *Handler) UsePickerForUnpickedAds(also ...*Service) {
	if h.Assets == nil {
		return
	}
	h.svc.WithAssetPicker(h.Assets.Preselected)
	for _, s := range also {
		if s != nil {
			s.WithAssetPicker(h.Assets.Preselected)
		}
	}
}
