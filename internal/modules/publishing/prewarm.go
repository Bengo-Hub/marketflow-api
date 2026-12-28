package publishing

import (
	"context"
	"errors"
	"net/http"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Post now goes out at once (owner 2026-12-02): a landscape or square video posted to a vertical
// platform (TikTok, Reels, Shorts) first needs its 9:16 copy, an encode that takes minutes. The
// copy is started when the publish dialog opens, and again the moment a post is scheduled, through
// the same EntReframer the worker uses (one job per version, so starting it twice costs nothing),
// so "Post now" rarely waits for it.

// prewarmTimeout bounds the background call that starts (or finds) the copy; the encode itself
// runs as a marketflow-ai job.
const prewarmTimeout = 30 * time.Second

// prewarm starts the 9:16 copy of an asset in the background when it needs one. It never blocks
// the request and never fails it.
func (h *Handler) prewarm(tenantID uuid.UUID, assetID uuid.UUID, v Video) {
	if h.Reframer == nil || !h.Store.CanReframe || !needsReframe(TikTok, v) {
		return
	}
	go func() {
		defer sharedcache.Recover(h.Logger, "start the 9:16 copy", zap.String("asset", assetID.String()))
		ctx, cancel := context.WithTimeout(context.Background(), prewarmTimeout)
		defer cancel()
		if _, _, err := h.Reframer.Vertical(ctx, tenantID.String(), assetID.String()); err != nil && !errors.Is(err, ErrReframePending) {
			h.Logger.Warn("start the 9:16 copy", zap.String("asset", assetID.String()), zap.Error(err))
		}
	}()
}

// Prepare handles POST /api/v1/publishing/assets/{assetId}/prepare: the publish dialog calls it
// when it opens, so the 9:16 copy a vertical platform needs is being made while the person picks
// accounts. It answers at once; preparing says whether a copy is needed.
// @Summary Start the 9:16 copy of a video before it is posted
// @Tags Publishing
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param assetId path string true "Video asset id"
// @Success 202 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/assets/{assetId}/prepare [post]
func (h *Handler) Prepare(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok || !h.allowed(w, r, tid) {
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "assetId"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid asset id", nil)
		return
	}
	// The video may be another business's, shared with this one: its copy belongs to the source.
	owner, _, err := assetOwner(r.Context(), h.Store.DB, tid, aid)
	if err != nil {
		h.fail(w, err)
		return
	}
	asset, err := h.Store.DB.CreativeAsset.Query().
		Where(creativeasset.IDEQ(aid), creativeasset.TenantIDEQ(owner), creativeasset.KindEQ("video"), creativeasset.PurgedAtIsNil()).
		Only(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	v := videoOf(asset)
	preparing := h.Reframer != nil && h.Store.CanReframe && needsReframe(TikTok, v)
	h.prewarm(owner, aid, v)
	httpapi.JSON(w, http.StatusAccepted, map[string]any{"preparing": preparing})
}
