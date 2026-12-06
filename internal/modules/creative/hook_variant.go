package creative

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Paid A/B of two hooks (drama-grade ads, Phase 4). From a finished video ad the owner makes "hook
// B": a revision whose first scene opens on another hook, everything else unchanged, so its render
// remakes only that opening (the scene cache). It waits for the owner like any revision: the same
// quote, approval and charge. Both videos then run as one boost, the main ad and an extra creative
// on one ad set budget; the optimiser pauses the clear loser as for any extra (worker
// ad_optimiser.go). Everything is version metadata: no new schema.

// MetaHookVariantOf marks hook B with the version it tests against; MetaHookVariant is its hook.
const (
	MetaHookVariantOf = "hook_variant_of"
	MetaHookVariant   = "hook_variant"
)

// MakeHookVariant makes hook B of a finished video ad, opening on hook. The new script passes the
// same checks as an owner's edit, before any revision is made.
func (s *Service) MakeHookVariant(ctx context.Context, tenantID, sourceID uuid.UUID, hook string) (*ent.CreativeVersion, error) {
	hook = strings.Join(strings.Fields(stripTags(hook)), " ")
	// A hook must fit the caption too: a music-only ad opens on it.
	if hook == "" || utf8.RuneCountInString(hook) > maxSceneCaption {
		return nil, invalid(fmt.Sprintf("hook is required, up to %d characters", maxSceneCaption))
	}
	src, err := s.version(ctx, tenantID, sourceID)
	if err != nil {
		return nil, err
	}
	script, err := scriptOf(src)
	if err != nil {
		return nil, err
	}
	musicOnly := audioModeOf(src.Metadata) == AudioModeMusic
	if !openScriptWith(&script, hook, musicOnly) {
		return nil, invalid("the video already opens on this hook; pick another one to test")
	}
	if err := script.validate(adPhotoCount(src.Metadata), len(strs(src.Metadata["footage_urls"])), videoKind(src), musicOnly); err != nil {
		return nil, err
	}
	v, err := s.ReviseVideoAd(ctx, tenantID, sourceID)
	if err != nil {
		return nil, err
	}
	if v, err = s.UpdateScript(ctx, tenantID, v.ID, ScriptInput{Script: &script}); err != nil {
		return nil, err
	}
	meta := copyMap(v.Metadata)
	meta[MetaHookVariantOf], meta[MetaHookVariant] = src.ID.String(), hook
	n, err := s.db.CreativeVersion.Update().
		Where(creativeversion.ID(v.ID), creativeversion.TenantID(tenantID), creativeversion.StatusEQ(StatusScriptReady)).
		SetMetadata(meta).Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: hook B is no longer waiting for review", ErrConflict)
	}
	return s.version(ctx, tenantID, v.ID)
}

// openScriptWith makes the first scene open on hook and reports whether that changed anything. A
// music-only ad has no narrator, so its opening caption is the hook; a presenter still speaks.
func openScriptWith(script *VideoScript, hook string, musicOnly bool) bool {
	first := &script.Scenes[0]
	if musicOnly && first.Shot != "presenter" {
		if strings.EqualFold(strings.TrimSpace(first.Caption), hook) {
			return false
		}
		first.Caption = hook
		return true
	}
	if firstSentenceOf(stripTags(first.Voiceover)) == firstSentenceOf(hook) {
		return false
	}
	first.Voiceover = OpenWithHook(first.Voiceover, hook)
	return true
}

var (
	leadVoiceTags = regexp.MustCompile(`^\s*(\[[^\]]*\]\s*)*`)
	anyVoiceTag   = regexp.MustCompile(`\[[^\]]*\]`)
)

func stripTags(s string) string { return strings.TrimSpace(anyVoiceTag.ReplaceAllString(s, "")) }

// firstSentenceOf is a line's first sentence, lower case, without its end mark.
func firstSentenceOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, ".?!"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// OpenWithHook replaces the first sentence of a voice-over with hook, keeping its leading voice
// tags ("[warm] "), the same rule marketflow-ai applies when it swaps in the best hook.
func OpenWithHook(voiceover, hook string) string {
	hook = stripTags(hook)
	if hook == "" {
		return voiceover
	}
	if !strings.ContainsAny(hook[len(hook)-1:], ".?!") {
		hook += "."
	}
	tags := leadVoiceTags.FindString(voiceover)
	rest := strings.TrimSpace(voiceover[len(tags):])
	if i := strings.IndexAny(rest, ".?!"); i >= 0 {
		rest = strings.TrimSpace(rest[i+1:])
	} else {
		rest = ""
	}
	out := strings.TrimSpace(tags) + " " + hook
	if rest != "" {
		out += " " + rest
	}
	return strings.TrimSpace(out)
}

// HookVariantInput names the hook to test.
type HookVariantInput struct {
	Hook string `json:"hook"`
}

// HookVariant handles POST /api/v1/creative/versions/{id}/hook-variant {hook}.
// @Summary Make hook B of a finished video ad for a paid A/B test
// @Description A revision that opens on another hook, waiting for the owner's approval; its render
// @Description remakes only the opening. Run both in one boost and the optimiser pauses the loser.
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Finished video ad version UUID"
// @Param body body HookVariantInput true "The hook to open on"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/hook-variant [post]
func (h *Handler) HookVariant(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in HookVariantInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	// The same gate as any other revision.
	if !h.requireBrandImages(w, r, tid) {
		return
	}
	v, err := h.svc.MakeHookVariant(r.Context(), tid, id, in.Hook)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, v)
}
