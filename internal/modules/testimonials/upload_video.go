package testimonials

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// UploadedFile finds a finished upload's stored video (the creative module's
// Service.UploadedVideoFile), so this module needs no import of it.
type UploadedFile func(ctx context.Context, tenantID, versionID uuid.UUID) (key string, bytes int64, err error)

// WithUploads lets a testimonial take one of the business's uploaded videos (owner 2026-12-01:
// an uploaded video can be a testimonial).
func (h *Handler) WithUploads(store *objectstore.Store, find UploadedFile) *Handler {
	if h.store == nil {
		h.store = store
	}
	h.uploads = find
	return h
}

// AttachUpload handles POST /api/v1/testimonials/{id}/video {version_id}: one of the business's
// uploaded (compressed) videos becomes the testimonial's video. The file is copied into the
// testimonial's own private media, so the Studio's draft clean up never removes it. A video over
// the testimonial limit is refused with a hint.
func (h *Handler) AttachUpload(w http.ResponseWriter, r *http.Request) {
	tenantID, err := tenantIDFromHeader(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "testimonial id must be a UUID", nil)
		return
	}
	var in struct {
		VersionID string `json:"version_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	vid, err := uuid.Parse(in.VersionID)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "version_id must be a UUID", nil)
		return
	}
	if h.uploads == nil || h.store == nil || !h.store.Enabled() {
		httpapi.Error(w, http.StatusServiceUnavailable, "media_unavailable", "videos cannot be added right now", nil)
		return
	}
	t, err := h.db.Testimonial.Query().Where(testimonial.ID(id), testimonial.TenantID(tenantID)).Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			httpapi.Error(w, http.StatusNotFound, "not_found", "testimonial not found", nil)
			return
		}
		httpapi.Error(w, http.StatusInternalServerError, "query_failed", "could not load the testimonial", nil)
		return
	}
	src, size, err := h.uploads(r.Context(), tenantID, vid)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "that uploaded video is not ready or no longer stored", nil)
		return
	}
	if size > maxMediaBytes {
		httpapi.Error(w, http.StatusBadRequest, "too_large", "that video is too big for a testimonial (40 MB); upload a shorter clip", nil)
		return
	}
	body, n, ctype, err := h.store.Open(r.Context(), src)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "that uploaded video is no longer stored", nil)
		return
	}
	defer body.Close()
	if ctype == "" {
		ctype = "video/mp4"
	}
	key, err := h.store.NewKey(objectstore.Owner{TenantID: tenantID.String()}, MediaType, ".mp4")
	if err == nil {
		err = h.store.PutStream(r.Context(), key, body, n, ctype)
	}
	if err != nil {
		h.logger.Error("testimonial video not copied", zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "media_failed", "the video could not be saved; try again", nil)
		return
	}
	meta := map[string]any{}
	for k, v := range t.Metadata {
		meta[k] = v
	}
	old, _ := meta["media_key"].(string)
	meta["media_key"], meta["media_kind"], meta["media_upload_version"] = key, "video", vid.String()
	saved, err := h.db.Testimonial.UpdateOneID(t.ID).SetMetadata(meta).Save(r.Context())
	if err != nil {
		_ = h.store.Delete(r.Context(), key)
		httpapi.Error(w, http.StatusInternalServerError, "update_failed", "could not save the testimonial", nil)
		return
	}
	if old != "" && old != key {
		if derr := h.store.Delete(r.Context(), old); derr != nil {
			h.logger.Warn("old testimonial media not deleted", zap.Error(derr))
		}
	}
	httpapi.JSON(w, http.StatusOK, h.adminView(saved))
}
