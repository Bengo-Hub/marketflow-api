package autopublish

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// honest blocks "cure" and offers better in its place.
type honest struct {
	better string
	err    error
}

func (f *honest) Review(_ context.Context, _ uuid.UUID, lines []compliance.Line, _, _ string) (compliance.Verdict, error) {
	v := compliance.Verdict{Status: compliance.StatusPass, Full: true, Rewrite: map[string]string{}}
	for _, l := range lines {
		if strings.Contains(l.Text, "cure") {
			v.Status = compliance.StatusBlocked
			v.Findings = append(v.Findings, compliance.Finding{Class: "legal", Line: l.Key, Quote: "cure", Reason: "It promises a cure.", Blocks: true})
			v.Rewrite[l.Key] = strings.ReplaceAll(l.Text, "cure", f.better)
		}
	}
	return v, f.err
}

func (f *honest) MediaWords(context.Context, uuid.UUID, string, bool) (compliance.Words, error) {
	return compliance.Words{}, f.err
}

// draft is an autopilot script waiting for its render.
func (f *fixture) draft(t *testing.T, voice string) *ent.CreativeVersion {
	t.Helper()
	ctx := context.Background()
	v, _ := f.video(t, StateActive, time.Time{})
	meta := v.Metadata
	meta["photo_urls"] = []any{"https://example.com/shea.jpg"}
	return f.db.CreativeVersion.UpdateOneID(v.ID).SetStatus(creative.StatusScriptReady).SetMetadata(meta).
		SetCopy(map[string]any{"script": map[string]any{"hooks": []any{"Dry skin?"}, "cta": "Order", "scenes": []any{
			map[string]any{"id": "s1", "duration_s": 5, "shot": "b_roll", "voiceover": voice},
			map[string]any{"id": "s2", "duration_s": 3, "shot": "end_card", "voiceover": "Order today."}}}}).SaveX(ctx)
}

func (f *fixture) ready(t *testing.T, id uuid.UUID) (bool, *ent.CreativeVersion) {
	t.Helper()
	ctx := context.Background()
	v := f.db.CreativeVersion.GetX(ctx, id)
	ok, err := f.p.scriptReady(ctx, v, readState(v), f.db.CreativeBrief.GetX(ctx, v.BriefID), f.agent)
	if err != nil {
		t.Fatal(err)
	}
	return ok, f.db.CreativeVersion.GetX(ctx, id)
}

// A script the gate holds back is put right by the team before anything is spent, once.
func TestScriptIsCorrectedOnce(t *testing.T) {
	f := newFixture(t)
	f.gate(&honest{better: "care"})
	v := f.draft(t, "A cure for dry skin.")
	ok, got := f.ready(t, v.ID)
	st := readState(got)
	if ok || st == nil || st.State != StateActive || !creative.WasCorrected(got) || got.Status != creative.StatusScriptReady {
		t.Fatalf("corrected, and the agent goes on: %v %v", ok, got.Metadata)
	}
	if ok, _ = f.ready(t, v.ID); !ok {
		t.Fatal("the corrected script goes on to its render")
	}

	// Held back again after its correction: the owner decides.
	f.db.CreativeVersion.UpdateOneID(v.ID).SetCopy(v.Copy).ExecX(context.Background())
	ok, got = f.ready(t, v.ID)
	if st = readState(got); ok || st.State != StateHeld || !strings.Contains(st.Reason, "It promises a cure") {
		t.Fatalf("handed over: %v", st.Raw)
	}
}

func TestScriptWithoutHonestWordsGoesToTheOwner(t *testing.T) {
	f := newFixture(t)
	f.gate(&honest{better: "sure cure"})
	ok, got := f.ready(t, f.draft(t, "A cure for dry skin.").ID)
	if st := readState(got); ok || st.State != StateHeld || creative.WasCorrected(got) {
		t.Fatalf("%v", st.Raw)
	}
}

func TestScriptWaitsWhileNobodyCanRead(t *testing.T) {
	f := newFixture(t)
	r := &honest{better: "care", err: errors.New("down")}
	f.gate(r)
	v := f.draft(t, "Soft skin all week.")
	ok, got := f.ready(t, v.ID)
	st := readState(got)
	if ok || st.State != StateActive || st.Raw[wordsCheckFailedKey] == nil {
		t.Fatalf("nothing is spent unread: %v", st.Raw)
	}
	r.err = nil
	if ok, got = f.ready(t, v.ID); !ok {
		t.Fatalf("read again: %v", got.Metadata)
	}
	if patch := wordsRead(st, nil); len(patch) != 1 || patch[wordsCheckFailedKey] != nil {
		t.Fatalf("the next step clears the mark: %v", patch)
	}
}

func TestHonestCaption(t *testing.T) {
	const caption = "The cure for dry skin\n\nCall 0712 345 678\nhttps://mf.example/f/shea\nPPB/2026/12"
	refused := func(rewrite map[string]string) error {
		return &compliance.Refusal{Verdict: compliance.Verdict{Status: compliance.StatusBlocked, Rewrite: rewrite}}
	}
	good := strings.Replace(caption, "The cure", "Care", 1)
	for name, c := range map[string]struct {
		answer error
		want   string
	}{
		"passed":            {nil, ""},
		"nobody could read": {compliance.ErrUnavailable, ""},
		"only the caption":  {refused(map[string]string{"caption": good}), good},
		"the video too":     {refused(map[string]string{"caption": good, "scene 1 voice": "Care"}), ""},
		"another line":      {refused(map[string]string{"scene 1 voice": "Care"}), ""},
		"lost the phone":    {refused(map[string]string{"caption": strings.Replace(good, "Call 0712 345 678", "Call us", 1)}), ""},
		"lost the link":     {refused(map[string]string{"caption": strings.Replace(good, "/f/shea", "", 1)}), ""},
		"lost the approval": {refused(map[string]string{"caption": strings.Replace(good, "PPB/2026/12", "", 1)}), ""},
	} {
		if got := honestCaption(c.answer, caption, "PPB/2026/12"); got != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}
