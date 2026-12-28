package creative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// The movement the "Make it move" box starts with (owner, 2026-12-28): written by marketflow-ai from
// the poster itself, the brand context and what the poster advertises, ready to edit. A poster is
// read once and keeps its idea. For an uploaded poster the same reading marks its words, logo and
// products, which stay as printed while the rest moves.

// metaMotionIdea is the version metadata key of the poster's reading.
const metaMotionIdea = "motion_idea"

const (
	// motionIdeaTimeout bounds the reading; the dialog shows the empty box after it.
	motionIdeaTimeout = 45 * time.Second
	// uploadClipSeconds is the length offered for an uploaded poster: the shortest video Google
	// takes in a Performance Max campaign.
	uploadClipSeconds = 10
	defaultClip       = 5
)

// ErrNoMotionIdea says the poster could not be read just now; the box then starts empty.
var ErrNoMotionIdea = errors.New("the poster could not be read just now; describe the movement yourself or try again")

// MotionIdea is what the "Make it move" box starts with.
type MotionIdea struct {
	Prompt  string `json:"prompt"`
	Seconds int    `json:"seconds"`
	// KeepsWords says the poster was uploaded with its own words, which stay as printed.
	KeepsWords bool `json:"keeps_words"`
}

// posterReading is marketflow-ai's motion-idea answer as it is kept on the version.
type posterReading struct {
	Motion string           `json:"motion"`
	Keep   []map[string]any `json:"keep"`
}

func readingOf(v *ent.CreativeVersion) (posterReading, bool) {
	var r posterReading
	b, err := json.Marshal(v.Metadata[metaMotionIdea])
	if err != nil || json.Unmarshal(b, &r) != nil {
		return posterReading{}, false
	}
	return r, strings.TrimSpace(r.Motion) != ""
}

// posterImage is a version's finished picture.
func posterImage(v *ent.CreativeVersion) string {
	for _, a := range v.Edges.Assets {
		if a.Kind == AssetImage && a.URL != "" {
			return a.URL
		}
	}
	return ""
}

// motionScene is the picture a clip starts from: the poster's stored scene without words, or the
// poster itself when it has none (an upload). whole says it is the latter.
func motionScene(src *ent.CreativeVersion) (scene string, whole bool, err error) {
	if err := finishedPosterOnly(src, "animated"); err != nil {
		return "", false, err
	}
	if s := storedScene(src); s != "" {
		return s, false, nil
	}
	if img := posterImage(src); img != "" {
		return img, true, nil
	}
	return "", false, fmt.Errorf("%w: this poster's picture is no longer stored; make a new version instead", ErrConflict)
}

// MotionIdea is the movement for a finished poster, read once and kept with it.
func (k *PostKit) MotionIdea(ctx context.Context, tenantID, id uuid.UUID) (*MotionIdea, error) {
	v, err := k.Svc.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	_, whole, err := motionScene(v)
	if err != nil {
		return nil, err
	}
	out := &MotionIdea{Seconds: defaultClip, KeepsWords: whole}
	if whole {
		out.Seconds = uploadClipSeconds
	}
	r, ok := readingOf(v)
	if !ok {
		if r, err = k.readPoster(ctx, v); err != nil {
			return nil, err
		}
	}
	out.Prompt = r.Motion
	return out, nil
}

// readPoster asks marketflow-ai to read the poster and keeps the answer on the version.
func (k *PostKit) readPoster(ctx context.Context, v *ent.CreativeVersion) (posterReading, error) {
	img := posterImage(v)
	if k.Jobs == nil || k.Jobs.aiBaseURL == "" || img == "" {
		return posterReading{}, ErrNoMotionIdea
	}
	body := map[string]any{"tenant_id": v.TenantID.String(), "image_url": img}
	if t, err := k.Svc.db.Tenant.Get(ctx, v.TenantID); err == nil {
		body["business"] = t.Name
	}
	if b, err := k.Svc.db.CreativeBrief.Get(ctx, v.BriefID); err == nil {
		body["offering"] = briefFacts(b)
	}
	data, status, err := k.Jobs.aiCall(ctx, http.MethodPost, "/api/v1/internal/creative/motion-idea", body, motionIdeaTimeout)
	var r posterReading
	if err != nil || status != http.StatusOK || json.Unmarshal(data, &r) != nil || strings.TrimSpace(r.Motion) == "" {
		k.Svc.logger.Warn("poster not read for its movement", zap.String("version_id", v.ID.String()), zap.Int("status", status), zap.Error(err))
		return posterReading{}, ErrNoMotionIdea
	}
	meta := copyMap(v.Metadata)
	meta[metaMotionIdea] = map[string]any{"motion": r.Motion, "keep": r.Keep}
	if err := k.Svc.db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).Exec(ctx); err != nil {
		k.Svc.logger.Warn("poster reading not kept", zap.String("version_id", v.ID.String()), zap.Error(err))
	}
	return r, nil
}

// MotionIdea handles POST /api/v1/creative/versions/{id}/motion-idea: the movement the "Make it
// move" box starts with. Free; a poster is read once.
// @Summary The movement suggested for a finished poster
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Poster version UUID"
// @Success 200 {object} MotionIdea
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 503 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/motion-idea [post]
func (h *Handler) MotionIdea(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.postKit == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", ErrNoMotionIdea.Error(), nil)
		return
	}
	httpapi.AllowLongWork(w, motionIdeaTimeout+10*time.Second)
	idea, err := h.postKit.MotionIdea(r.Context(), tid, id)
	switch {
	case errors.Is(err, ErrNoMotionIdea):
		httpapi.Error(w, http.StatusServiceUnavailable, "not_read", err.Error(), nil)
	case err != nil:
		h.fail(w, err)
	default:
		httpapi.JSON(w, http.StatusOK, idea)
	}
}
