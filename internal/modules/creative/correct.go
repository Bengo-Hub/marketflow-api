package creative

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// The correction loop of the compliance gate (owner, 2026-12-26). An ad the gate holds back goes to
// the team: the honest wording takes the place of every flagged line and the gate reads the ad
// again, two rounds at most. The owner sees each changed line before and after and still approves
// the ad. A poster keeps its picture, so new words cost nothing. A finished video ad opens as a new
// script in which only the scenes with changed words are made again once the owner starts it; a
// script not rendered yet is corrected where it is. A file the owner made elsewhere is never changed.

// correctRounds is how often the wording is put right before a person has to do it.
const correctRounds = 2

// metaCorrection is version metadata {of, changes}: the version it corrects (missing for a script
// corrected in place) and the changed lines.
const metaCorrection = "correction"

// LineChange is one line the team corrected.
type LineChange struct {
	Line   string `json:"line"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// notCorrectable says in plain words why the team cannot correct a version, "" when it can.
func notCorrectable(v *ent.CreativeVersion) string {
	made, _ := v.Metadata["finished"].(bool)
	switch {
	case isUpload(v) || made:
		return "this is your own file, and MarketFlow never changes what it shows"
	case v.Kind == KindVideo && v.Status == StatusReady:
		return "a moving poster takes its words from its poster; correct the poster and use Make it move again"
	case v.Kind == KindPoster && v.Status == StatusReady:
		if storedScene(v) == "" {
			return "the words of this poster are part of its picture; make a new version instead"
		}
		return ""
	case v.Kind == KindVideoAd && (v.Status == StatusReady || v.Status == StatusScriptReady):
		return ""
	}
	return "only an ad waiting for your review can be corrected"
}

// offerCorrection marks a refusal the team can put right, so the owner gets that choice.
func offerCorrection(err error, v *ent.CreativeVersion) error {
	var ref *compliance.Refusal
	if errors.As(err, &ref) && len(ref.Rewrite) > 0 && notCorrectable(v) == "" {
		ref.Correct = "/creative/versions/" + v.ID.String() + "/correct"
	}
	return err
}

// Correct has the team put a held back ad right and returns the version to look at next: the
// corrected poster, the video's new script, or the same script.
func (s *Service) Correct(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if why := notCorrectable(v); why != "" {
		return nil, fmt.Errorf("%w: %s", ErrConflict, why)
	}
	words, err := s.honestWords(ctx, v)
	if err != nil {
		return nil, err
	}
	changes := changedLines(v.Copy, words)
	if len(changes) == 0 {
		return nil, fmt.Errorf("%w: nothing in this ad needs a correction", ErrConflict)
	}
	if v.Kind == KindPoster {
		return s.reviseWords(ctx, v, words, map[string]any{metaCorrection: map[string]any{"of": v.ID.String(), "changes": changes}})
	}
	return s.correctScript(ctx, v, words, changes)
}

// honestWords is the version's copy with an honest wording for every line the gate holds back.
func (s *Service) honestWords(ctx context.Context, v *ent.CreativeVersion) (map[string]any, error) {
	ctx, cancel := compliance.Patience(ctx)
	defer cancel()
	c := compliance.Check{TenantID: v.TenantID, Subject: "creative_version", SubjectID: &v.ID}
	c.Offering, c.Facts = s.offeringOf(ctx, v)
	words := copyMap(v.Copy)
	for round := 0; ; round++ {
		c.Lines = copyLines(words)
		err := s.gate.Pass(ctx, c)
		if err == nil {
			return words, nil
		}
		var ref *compliance.Refusal
		if !errors.As(err, &ref) {
			return nil, err
		}
		if round == correctRounds || !putLines(words, ref.Rewrite) {
			return nil, fmt.Errorf("%w: your team found no honest wording for this, so please change it yourself. %s", ErrConflict, ref.Error())
		}
	}
}

// putLines puts the new wording of the named lines into words and reports whether any changed.
func putLines(words map[string]any, rewrite map[string]string) bool {
	changed := false
	eachLine(words, func(key, text string) string {
		if t := strings.TrimSpace(rewrite[key]); t != "" && t != text {
			changed = true
			return t
		}
		return text
	})
	return changed
}

// changedLines lists the lines that differ between two copies of the same ad.
func changedLines(before, after map[string]any) []LineChange {
	old := map[string]string{}
	for _, l := range copyLines(before) {
		old[l.Key] = l.Text
	}
	var out []LineChange
	for _, l := range copyLines(after) {
		if was := old[l.Key]; was != l.Text {
			out = append(out, LineChange{Line: l.Key, Before: was, After: l.Text})
		}
	}
	return out
}

// correctScript puts corrected words into a video ad's script: the same draft while it is a script,
// a revision once the video is made.
func (s *Service) correctScript(ctx context.Context, v *ent.CreativeVersion, words map[string]any, changes []LineChange) (*ent.CreativeVersion, error) {
	script, err := scriptOf(&ent.CreativeVersion{Copy: words})
	if err != nil {
		return nil, err
	}
	// Checked before a revision is made, so a line that came back too long leaves no draft behind.
	if err := script.validate(adPhotoCount(v.Metadata), len(strs(v.Metadata["footage_urls"])), videoKind(v), audioModeOf(v.Metadata) == AudioModeMusic); err != nil {
		return nil, err
	}
	in := ScriptInput{Script: &script}
	if card, ok := words["end_card"].(map[string]any); ok {
		in.EndCard = card
	}
	target, correction := v, map[string]any{"changes": changes}
	if v.Status == StatusReady {
		if target, err = s.ReviseVideoAd(ctx, v.TenantID, v.ID); err != nil {
			return nil, err
		}
		correction["of"] = v.ID.String()
	}
	if _, err := s.UpdateScript(ctx, v.TenantID, target.ID, in); err != nil {
		return nil, err
	}
	if err := addVersionMeta(ctx, s.db, v.TenantID, target.ID, map[string]any{metaCorrection: correction}); err != nil {
		return nil, err
	}
	return s.version(ctx, v.TenantID, target.ID)
}

// WasCorrected reports whether the team corrected a version's words already.
func WasCorrected(v *ent.CreativeVersion) bool { return v.Metadata[metaCorrection] != nil }

// CheckScript passes a video ad's script through the gate before its render is paid for. A person is
// stopped only by what can never go out: a doubt is theirs to settle when they approve the video,
// and a gate without an answer is asked again then. An automatic run is stopped by both.
func (s *Service) CheckScript(ctx context.Context, v *ent.CreativeVersion, automatic bool) error {
	if v.Kind != KindVideoAd || !s.gate.On(ctx) || !s.gate.Covers(ctx, v.CreatedAt) {
		return nil
	}
	ctx, cancel := compliance.Patience(ctx)
	defer cancel()
	c := compliance.Check{TenantID: v.TenantID, Subject: "creative_version", SubjectID: &v.ID, Lines: copyLines(v.Copy), Automatic: automatic}
	c.Offering, c.Facts = s.offeringOf(ctx, v)
	err := s.gate.Pass(ctx, c)
	var ref *compliance.Refusal
	if !automatic && (!errors.As(err, &ref) || !ref.Blocked()) {
		return nil
	}
	return offerCorrection(err, v)
}

// scriptMayStart is CheckScript for a person about to spend credits on a script's pictures or its
// video. Any other version passes: the step itself says what is wrong with it.
func (s *Service) scriptMayStart(ctx context.Context, tenantID, id uuid.UUID) error {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if v.Status != StatusScriptReady {
		return nil
	}
	return s.CheckScript(ctx, v, false)
}

// RenderReviewed is RenderVideoAd for a person: the script passes the gate first.
func (s *Service) RenderReviewed(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	if err := s.scriptMayStart(ctx, tenantID, id); err != nil {
		return nil, err
	}
	return s.RenderVideoAd(ctx, tenantID, id)
}

// Correct handles POST /api/v1/creative/versions/{id}/correct: the team puts the honest wording in
// place of every line the compliance gate holds back. Free: a poster keeps its picture, and a
// finished video opens as a new script, waiting for the owner. The answer's metadata.correction
// lists each line before and after.
// @Summary Have the team correct an ad the compliance gate holds back
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Success 202 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 429 {object} httpapi.ErrorResponse
// @Failure 503 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/correct [post]
func (h *Handler) Correct(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	compliance.Request(w)
	v, err := h.svc.Correct(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// eachLine visits every line of an ad's copy under the name its owner knows it by: a poster's words,
// a video ad's script and its end card. What visit returns takes the line's place in words; parts of
// words shared with another copy are replaced, never changed.
func eachLine(words map[string]any, visit func(key, text string) string) {
	line := func(key string, text *string) bool {
		was := strings.TrimSpace(*text)
		if was == "" {
			return false
		}
		now := visit(key, was)
		if now == was {
			return false
		}
		*text = now
		return true
	}
	for _, k := range []string{"headline", "subline", "price", "cta", "caption", "primary_text", "body"} {
		if t := str(words[k]); line(k, &t) {
			words[k] = t
		}
	}
	points, changed := slices.Clone(strs(words["points"])), false
	for i := range points {
		changed = line(fmt.Sprintf("point %d", i+1), &points[i]) || changed
	}
	if changed {
		words["points"] = points
	}
	if script, err := scriptOf(&ent.CreativeVersion{Copy: words}); err == nil {
		changed = false
		for i := range script.Hooks {
			changed = line(fmt.Sprintf("hook %d", i+1), &script.Hooks[i]) || changed
		}
		for i := range script.Scenes {
			changed = line(fmt.Sprintf("scene %d voice", i+1), &script.Scenes[i].Voiceover) || changed
			changed = line(fmt.Sprintf("scene %d caption", i+1), &script.Scenes[i].Caption) || changed
		}
		if line("script call to action", &script.CTA) || changed {
			words["script"] = toMap(script)
		}
	}
	if old, ok := words["end_card"].(map[string]any); ok {
		card := copyMap(old)
		changed = false
		for _, k := range []string{"headline", "subline", "price", "cta"} {
			if t := str(card[k]); line("end card "+k, &t) {
				card[k], changed = t, true
			}
		}
		if changed {
			words["end_card"] = card
		}
	}
}
