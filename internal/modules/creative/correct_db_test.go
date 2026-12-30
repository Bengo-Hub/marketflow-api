package creative

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// honestReader is wordReader with an honest wording for every line it holds back; a stubborn one
// words it no better.
type honestReader struct {
	wordReader
	stubborn bool
	rounds   int
}

func (f *honestReader) Review(ctx context.Context, tid uuid.UUID, lines []compliance.Line, offering, facts string) (compliance.Verdict, error) {
	v, err := f.wordReader.Review(ctx, tid, lines, offering, facts)
	f.rounds++
	v.Rewrite = map[string]string{}
	for _, l := range lines {
		if !strings.Contains(l.Text, "cure") && !strings.Contains(l.Text, "best") {
			continue
		}
		if f.stubborn {
			v.Rewrite[l.Key] = l.Text + " again"
			continue
		}
		v.Rewrite[l.Key] = strings.NewReplacer("a cure for", "care for", "best", "good").Replace(l.Text)
	}
	return v, err
}

func changesOf(t *testing.T, meta map[string]any) []string {
	t.Helper()
	c, _ := meta[metaCorrection].(map[string]any)
	list, _ := c["changes"].([]any)
	var out []string
	for _, e := range list {
		m, _ := e.(map[string]any)
		out = append(out, str(m["line"])+": "+str(m["before"])+" > "+str(m["after"]))
	}
	return out
}

func TestCorrectPosterKeepsThePicture(t *testing.T) {
	s, tid := gated(t, &honestReader{})
	ctx := context.Background()
	scene := map[string]any{"scene_url": "https://media.example.com/scene.png"}
	v := finished(t, s, tid, KindPoster, map[string]any{"headline": "The best shea butter", "subline": "Soft skin", "cta": "Order now"}, scene)

	var ref *compliance.Refusal
	if _, err := s.Approve(ctx, tid, v.ID, nil); !errors.As(err, &ref) || ref.Correct != "/creative/versions/"+v.ID.String()+"/correct" {
		t.Fatalf("the refusal offers the correction: %v", err)
	}
	got, err := s.Correct(ctx, tid, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID == v.ID || got.Status != StatusQueued || got.Copy["headline"] != "The good shea butter" || got.Copy["subline"] != "Soft skin" {
		t.Fatalf("%s %v", got.Status, got.Copy)
	}
	if got.Metadata["recompose"] != true || got.Metadata["scene_url"] != scene["scene_url"] {
		t.Fatalf("the picture stays, so it is free: %v", got.Metadata)
	}
	saved := s.db.CreativeVersion.GetX(ctx, got.ID)
	if c := changesOf(t, saved.Metadata); !slices.Equal(c, []string{"headline: The best shea butter > The good shea butter"}) || !WasCorrected(saved) {
		t.Fatalf("before and after: %v", c)
	}
	if old := s.db.CreativeVersion.GetX(ctx, v.ID); old.Copy["headline"] != "The best shea butter" || old.Status != StatusReady {
		t.Fatalf("the first one stays as it was: %s %v", old.Status, old.Copy)
	}
	if _, err := s.Correct(ctx, tid, finished(t, s, tid, KindPoster, map[string]any{"headline": "Soft skin"}, scene).ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("nothing to correct: %v", err)
	}
}

func TestCorrectNeverTouchesTheOwnersFile(t *testing.T) {
	s, tid := gated(t, &honestReader{})
	ctx := context.Background()
	bad := map[string]any{"headline": "The best shea butter"}
	for name, v := range map[string]struct {
		kind string
		meta map[string]any
	}{
		"finished elsewhere": {KindPoster, map[string]any{"finished": true, "scene_url": "https://media.example.com/scene.png"}},
		"words in picture":   {KindPoster, map[string]any{}},
		"moving poster":      {KindVideo, map[string]any{}},
	} {
		held := finished(t, s, tid, v.kind, bad, v.meta)
		if _, err := s.Correct(ctx, tid, held.ID); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: %v", name, err)
		}
		var ref *compliance.Refusal
		if _, err := s.Approve(ctx, tid, held.ID, nil); !errors.As(err, &ref) || ref.Correct != "" {
			t.Errorf("%s: no correction is offered: %v", name, err)
		}
	}
}

func TestCorrectVideoScript(t *testing.T) {
	s, tid := gated(t, &honestReader{})
	ctx := context.Background()
	script := turnScript()
	script.Scenes[1].Voiceover = "This is a cure for dry skin."
	words := map[string]any{"script": toMap(script), "end_card": map[string]any{"headline": "Shea butter", "cta": "Order now"}}
	meta := map[string]any{"photo_urls": []any{"https://example.com/shea.jpg"}}

	// A finished video opens as a new script: only the scene with new words is made again.
	made := finished(t, s, tid, KindVideoAd, words, meta)
	got, err := s.Correct(ctx, tid, made.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := scriptOf(got)
	if err != nil || got.ID == made.ID || got.Status != StatusScriptReady || got.Metadata["revision_of"] != made.ID.String() {
		t.Fatalf("%s %v %v", got.Status, got.Metadata, err)
	}
	if fixed.Scenes[1].Voiceover != "This is care for dry skin." || fixed.Scenes[0].Voiceover != script.Scenes[0].Voiceover || fixed.Scenes[1].ID != "s2" {
		t.Fatalf("%+v", fixed.Scenes)
	}
	if c := changesOf(t, got.Metadata); !slices.Equal(c, []string{"scene 2 voice: This is a cure for dry skin. > This is care for dry skin."}) {
		t.Fatalf("before and after: %v", c)
	}

	// A script not made yet is corrected where it is. Before its render only a breach stops a person.
	draft := finished(t, s, tid, KindVideoAd, words, meta)
	s.db.CreativeVersion.UpdateOneID(draft.ID).SetStatus(StatusScriptReady).ExecX(ctx)
	var ref *compliance.Refusal
	if _, err := s.RenderReviewed(ctx, tid, draft.ID); !errors.As(err, &ref) || ref.Correct == "" {
		t.Fatalf("a breach stops the render before it is paid: %v", err)
	}
	if got, err = s.Correct(ctx, tid, draft.ID); err != nil || got.ID != draft.ID || !WasCorrected(got) {
		t.Fatalf("in place: %v", err)
	}
	if err := s.scriptMayStart(ctx, tid, draft.ID); err != nil {
		t.Fatalf("the corrected script may start: %v", err)
	}
}

func TestCheckScriptStopsAPersonOnlyForABreach(t *testing.T) {
	r := &honestReader{}
	s, tid := gated(t, r)
	ctx := context.Background()
	script := turnScript()
	script.Hooks[0] = "The best butter?"
	v := finished(t, s, tid, KindVideoAd, map[string]any{"script": toMap(script)}, map[string]any{})
	if err := s.CheckScript(ctx, v, false); err != nil {
		t.Fatalf("a doubt waits for the approval: %v", err)
	}
	var ref *compliance.Refusal
	if err := s.CheckScript(ctx, v, true); !errors.As(err, &ref) || ref.MayOverride {
		t.Fatalf("an automatic run stops at a doubt: %v", err)
	}
	r.err = errors.New("down")
	script.Hooks[0] = "Soft skin?"
	v = finished(t, s, tid, KindVideoAd, map[string]any{"script": toMap(script)}, map[string]any{})
	if err := s.CheckScript(ctx, v, false); err != nil {
		t.Fatalf("no answer does not stop a person: %v", err)
	}
	if err := s.CheckScript(ctx, v, true); !errors.Is(err, compliance.ErrUnavailable) {
		t.Fatalf("an automatic run waits: %v", err)
	}
}

// The team tries twice, then says so plainly instead of going round again.
func TestCorrectGivesUp(t *testing.T) {
	r := &honestReader{stubborn: true}
	s, tid := gated(t, r)
	ctx := context.Background()
	v := finished(t, s, tid, KindPoster, map[string]any{"headline": "The best shea butter"}, map[string]any{"scene_url": "https://media.example.com/scene.png"})
	_, err := s.Correct(ctx, tid, v.ID)
	var ref *compliance.Refusal
	if !errors.Is(err, ErrConflict) || errors.As(err, &ref) || !strings.Contains(err.Error(), "change it yourself") {
		t.Fatalf("%v", err)
	}
	if r.rounds != correctRounds+1 {
		t.Fatalf("read %d times", r.rounds)
	}
	if n := s.db.CreativeVersion.Query().Where(creativeversion.BriefID(v.BriefID)).CountX(ctx); n != 1 {
		t.Fatalf("no version is left behind: %d", n)
	}
}

func TestCorrectRoute(t *testing.T) {
	s, tid := gated(t, &honestReader{})
	h := NewHandler(s, nil, nil, zap.NewNop())
	router := chi.NewRouter()
	router.Post("/versions/{id}/correct", h.Correct)
	router.Post("/versions/{id}/approve", h.Approve)
	v := finished(t, s, tid, KindPoster, map[string]any{"headline": "The best shea butter"}, map[string]any{"scene_url": "https://media.example.com/scene.png"})
	call := func(tenant uuid.UUID, step string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/versions/"+v.ID.String()+"/"+step, http.NoBody)
		r.Header.Set("X-Tenant-ID", tenant.String())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	if w := call(tid, "approve"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"correct":"/creative/versions/`+v.ID.String()+`/correct"`) {
		t.Fatalf("refusal: %d %s", w.Code, w.Body)
	}
	if w := call(uuid.New(), "correct"); w.Code != http.StatusNotFound {
		t.Fatalf("another business: %d %s", w.Code, w.Body)
	}
	if w := call(tid, "correct"); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"after":"The good shea butter"`) {
		t.Fatalf("corrected: %d %s", w.Code, w.Body)
	}
}
