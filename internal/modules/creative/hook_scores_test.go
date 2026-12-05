package creative

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// hookScoredReply is marketflow-ai's script reply with hook_scores exactly as team.HookScore
// marshals them (field names are the contract between the two services).
var hookScoredReply = strings.Replace(scriptReply, `"credits_charged":1`,
	`"hook_scores":[{"hook":"Dry skin?","stop":0.9,"curiosity":0.7,"clarity":0.8,"honesty":1,"score":0.86,"source":"model","chosen":true},`+
		`{"hook":"Why does your skin crack in July?","stop":0.6,"curiosity":0.9,"clarity":0.7,"honesty":1,"score":0.78,"source":"model"},`+
		`{"hook":"  ","score":0.1,"source":"model"}],"credits_charged":1`, 1)

// The script's hook scores reach version metadata for the Studio's review, decoded by the ai's names.
func TestWriteScriptKeepsHookScores(t *testing.T) {
	if !strings.Contains(hookScoredReply, `"hook_scores"`) {
		t.Fatal("the fixture lost its hook scores")
	}
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	v, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{CTA: "Order on WhatsApp"})
	if err != nil {
		t.Fatal(err)
	}
	ai := &fakeJobs{jobs: map[string]string{}, scriptBody: hookScoredReply, tenant: tid.String()}
	srv := ai.server(t, "svc-key")
	NewRenderer(db, srv.URL, "svc-key", zap.NewNop()).Tick(ctx)
	got, _ := s.GetVersion(ctx, tid, v.ID)
	list, _ := got.Metadata[metaHookScores].([]any)
	if got.Status != StatusScriptReady || len(list) != 2 {
		t.Fatalf("two scored hooks kept (the empty one dropped): %s %v", got.Status, got.Metadata[metaHookScores])
	}
	first, _ := list[0].(map[string]any)
	second, _ := list[1].(map[string]any)
	if first["hook"] != "Dry skin?" || first["score"] != 0.86 || first["stop"] != 0.9 || first["curiosity"] != 0.7 ||
		first["clarity"] != 0.8 || first["honesty"] != float64(1) || first["source"] != "model" || first["chosen"] != true {
		t.Fatalf("first hook: %v", first)
	}
	if second["score"] != 0.78 || second["chosen"] != nil {
		t.Fatalf("second hook: %v", second)
	}

	// A script written without scores drops the old ones.
	meta := copyMap(got.Metadata)
	meta[metaHookScores] = []any{map[string]any{"hook": "old"}}
	_ = db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).SetStatus(StatusRendering).Exec(ctx)
	ai.scriptBody = scriptReply
	fresh, _ := s.GetVersion(ctx, tid, v.ID)
	NewRenderer(db, srv.URL, "svc-key", zap.NewNop()).writeScript(ctx, fresh)
	got, _ = s.GetVersion(ctx, tid, v.ID)
	if _, ok := got.Metadata[metaHookScores]; ok {
		t.Fatalf("stale hook scores dropped: %v", got.Metadata[metaHookScores])
	}
}
