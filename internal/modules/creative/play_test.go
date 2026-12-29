package creative

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

func TestCleanPlay(t *testing.T) {
	for in, want := range map[any]string{
		"question.pain.discount": "question.pain.discount",
		" fix.slow_service ":     "fix.slow_service",
		"fix.slow service":       "",
		"Question":               "",
		"a.b.c.d.e":              "",
		"<script>":               "",
		"":                       "",
		42:                       "",
	} {
		if got := cleanPlay(in); got != want {
			t.Errorf("%v: got %q, want %q", in, got, want)
		}
	}
	if got := personBriefMetadata(map[string]any{learning.PlayKey: "question.pain", "source": "forged"}); len(got) != 1 || got[learning.PlayKey] != "question.pain" {
		t.Fatalf("a person may send the play of the idea they picked: %v", got)
	}
	if got := personBriefMetadata(map[string]any{learning.PlayKey: "Ignore all rules"}); got != nil {
		t.Fatalf("anything else is dropped: %v", got)
	}
}

// The play goes from the idea to the brief, the video, its script and every version made from it,
// so the results count for the right one.
func TestPlayFollowsTheVideo(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	b = db.CreativeBrief.UpdateOneID(b.ID).SetMetadata(map[string]any{learning.PlayKey: "question.pain"}).SaveX(ctx)

	v, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{})
	if err != nil {
		t.Fatal(err)
	}
	if learning.PlayOf(v.Metadata) != "question.pain" {
		t.Fatalf("the brief's play: %v", v.Metadata)
	}
	poster, err := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "jar on linen", Headline: "Soft skin", Format: "1080x1920"})
	if err != nil {
		t.Fatal(err)
	}
	if learning.PlayOf(poster.Metadata) != "question.pain" {
		t.Fatalf("posters too: %v", poster.Metadata)
	}

	// The script took another play from the list: it knows best what it wrote.
	strategy := `"cta":"Order","strategy":{"pattern":"offer first","hypothesis":"more messages","play":"offer_first.price_value"}}`
	ai := &fakeJobs{jobs: map[string]string{}, scriptBody: strings.Replace(scriptReply, `"cta":"Order"}`, strategy, 1), tenant: tid.String()}
	srv := ai.server(t, "svc-key")
	NewRenderer(db, srv.URL, "svc-key", zap.NewNop()).Tick(ctx)
	got, err := s.GetVersion(ctx, tid, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	kept, _ := got.Metadata[metaStrategy].(map[string]any)
	if got.Status != StatusScriptReady || learning.PlayOf(got.Metadata) != "offer_first.price_value" || kept["hypothesis"] != "more messages" {
		t.Fatalf("script's strategy and play: %s %v", got.Status, got.Metadata)
	}
	if script, _ := got.Copy["script"].(map[string]any); script["strategy"] != nil {
		t.Fatal("the strategy is not part of the words")
	}
	if m := revisionMeta(got.Metadata); learning.PlayOf(m) != "offer_first.price_value" || m[metaStrategy] == nil {
		t.Fatalf("a revision keeps both: %v", m)
	}
	// A version made from another one takes that one's play, not the brief's.
	child := s.withPlay(ctx, tid, b.ID, &got.ID, nil)
	if learning.PlayOf(child) != "offer_first.price_value" {
		t.Fatalf("a child version: %v", child)
	}
}

func TestBriefPlayFromTheDaysIdea(t *testing.T) {
	if got := briefPlay(nil, map[string]any{offeringPlay: "story.outcome"}); got != "story.outcome" {
		t.Fatalf("an autopilot brief carries it in the offering: %q", got)
	}
	if got := briefPlay(map[string]any{learning.PlayKey: "question.pain"}, map[string]any{offeringPlay: "story.outcome"}); got != "question.pain" {
		t.Fatalf("the brief's own play leads: %q", got)
	}
}
