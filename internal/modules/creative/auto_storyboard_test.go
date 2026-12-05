package creative

import (
	"context"
	"testing"

	"go.uber.org/zap"
)

// A video ad made with auto_storyboard (a WhatsApp request, marketflow-ai make_media.go) goes on to
// its storyboard once the Studio writer's script is ready; the writer is told the market's people.
// Without it the script waits for the owner as before.
func TestAutoStoryboardAfterScript(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	db.Tenant.Create().SetID(tid).SetName("Auto " + tid.String()).SetSlug("auto-" + tid.String()).SetCountry("KE").SaveX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(context.Background()) })
	b := newBrief(t, s, tid)

	auto, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{AutoStoryboard: true})
	if err != nil {
		t.Fatal(err)
	}
	if auto.Metadata[metaAutoStoryboard] != true {
		t.Fatalf("auto_storyboard not kept: %v", auto.Metadata)
	}
	ai := &fakeJobs{jobs: map[string]string{}, scriptBody: scriptReply, tenant: tid.String()}
	srv := ai.server(t, "svc-key")
	r := NewRenderer(db, srv.URL, "svc-key", zap.NewNop())
	r.Tick(ctx)
	if len(ai.scripts) != 1 || ai.scripts[0]["people"] != "Black Kenyan" {
		t.Fatalf("script calls: %v", ai.scripts)
	}
	got, _ := s.GetVersion(ctx, tid, auto.ID)
	if got.Status != StatusQueued || stage(got) != StageStoryboard || got.Copy["script"] == nil || got.Metadata[metaAutoStoryboard] != nil {
		t.Fatalf("after the script: %s %s %v", got.Status, stage(got), got.Metadata)
	}

	plain, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{})
	if err != nil {
		t.Fatal(err)
	}
	r.Tick(ctx)
	if got, _ := s.GetVersion(ctx, tid, plain.ID); got.Status != StatusScriptReady {
		t.Fatalf("a plain video ad waits for the owner: %s", got.Status)
	}
}
