package creative

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// A storyboard whose words the check refuses goes back to the script with the reason, editable;
// it is not left failed, where Try again would only meet the same refusal (owner, 2026-12-03).
func TestStoryboardWordsRefusalReturnsToTheScript(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	v, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{Kind: VideoPresenter, ActorPrompt: "a warm Kenyan mother", Delivery: "kids"})
	if err != nil {
		t.Fatal(err)
	}
	ai := &fakeJobs{jobs: map[string]string{}, scriptBody: presenterScript, tenant: tid.String()}
	srv := ai.server(t, "svc-key")
	r := NewRenderer(db, srv.URL, "svc-key", zap.NewNop())
	r.Tick(ctx) // the script

	ai.startStatus = http.StatusUnprocessableEntity
	ai.startBody = `{"error":"Before I make this video: \"Best in Kenya\" is not in your facts.","code":"copy_review","claim":"Best in Kenya"}`
	if _, err := s.MakeStoryboard(ctx, tid, v.ID); err != nil {
		t.Fatal(err)
	}
	r.Tick(ctx)
	got, err := db.CreativeVersion.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusScriptReady || stage(got) != StageScript {
		t.Fatalf("status %q stage %q, want the script back", got.Status, stage(got))
	}
	if msg := str(got.Metadata["storyboard_error"]); !strings.Contains(msg, "Best in Kenya") {
		t.Fatalf("storyboard_error = %q", msg)
	}
}
