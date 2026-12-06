package creative

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// finishedTemplate is a finished two-scene template ad.
func finishedTemplate(t *testing.T, s *Service, tid uuid.UUID, mode string) *ent.CreativeVersion {
	t.Helper()
	ctx := context.Background()
	b := newBrief(t, s, tid)
	v, err := s.insertVersion(ctx, tid, b.ID, nil, KindVideoAd, "standard", "1080x1920",
		map[string]any{"script": map[string]any{"hooks": []any{"Meet our till.", "Why did the till stop?"}, "scenes": []any{
			map[string]any{"id": "s1", "duration_s": 3.0, "shot": "product_clip", "asset": 1.0, "visual": "the till", "voiceover": "[warm] Meet our till. It never stops.", "caption": "Meet our till"},
			map[string]any{"id": "s2", "duration_s": 3.0, "shot": "product_clip", "asset": 1.0, "visual": "the shop", "voiceover": "Order today.", "caption": "Order today"},
		}}},
		map[string]any{"video_kind": VideoTemplate, metaAudioMode: mode, "photo_urls": []any{"https://example.com/till.jpg"}})
	if err != nil {
		t.Fatal(err)
	}
	return v.Update().SetStatus(StatusReady).SaveX(ctx)
}

func TestMakeHookVariant(t *testing.T) {
	s := NewService(openDB(t), zap.NewNop())
	tid := newTenant(t, s.db)
	ctx := context.Background()
	const hook = "Why did the till stop?"

	voiced := finishedTemplate(t, s, tid, AudioModeMusicVoice)
	b, err := s.MakeHookVariant(ctx, tid, voiced.ID, hook)
	if err != nil {
		t.Fatal(err)
	}
	script, _ := scriptOf(b)
	if script.Scenes[0].Voiceover != "[warm] Why did the till stop? It never stops." || script.Scenes[1].Voiceover != "Order today." {
		t.Fatalf("only the opening changes: %+v", script.Scenes)
	}
	if b.Status != StatusScriptReady || b.Metadata[MetaHookVariantOf] != voiced.ID.String() || learning.OpeningHook(b) != hook {
		t.Fatalf("hook B waits for the owner, marked: %s %v", b.Status, b.Metadata)
	}

	music := finishedTemplate(t, s, tid, AudioModeMusic)
	b, err = s.MakeHookVariant(ctx, tid, music.ID, hook)
	if err != nil {
		t.Fatal(err)
	}
	script, _ = scriptOf(b)
	if script.Scenes[0].Caption != hook || script.Scenes[0].Voiceover != "[warm] Meet our till. It never stops." {
		t.Fatalf("a music-only ad opens on its caption: %+v", script.Scenes[0])
	}

	// A refused hook leaves no draft behind.
	drafts := func() int { return s.db.CreativeVersion.Query().Where(creativeversion.TenantID(tid)).CountX(ctx) }
	before := drafts()
	for _, bad := range []string{"", "Meet our till"} {
		if _, err := s.MakeHookVariant(ctx, tid, voiced.ID, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("hook %q: %v", bad, err)
		}
	}
	if _, err := s.MakeHookVariant(ctx, uuid.New(), voiced.ID, hook); !ent.IsNotFound(err) {
		t.Fatalf("another tenant: %v", err)
	}
	if after := drafts(); after != before {
		t.Fatalf("drafts %d, want %d", after, before)
	}
}

// The worker's renderer (no Handler) carries a confirmed scene change on to its render once the
// still is drawn; before 2026-12-06 only the API's did.
func TestWorkerSettledSceneChangeRenders(t *testing.T) {
	s := NewService(openDB(t), zap.NewNop())
	tid := newTenant(t, s.db)
	ctx := context.Background()
	rev, err := s.ReviseVideoAd(ctx, tid, finishedTemplate(t, s, tid, AudioModeMusic).ID)
	if err != nil {
		t.Fatal(err)
	}
	meta := copyMap(rev.Metadata)
	meta["stage"], meta[metaChangeRender] = StageStoryboard, map[string]any{"by": uuid.NewString()}
	rev = rev.Update().SetStatus(StatusRendering).SetMetadata(meta).SaveX(ctx)

	// The job as marketflow-ai reports it.
	var job Job
	if err := json.Unmarshal([]byte(`{"kind":"storyboard","status":"done","result":{"storyboard":{"stills":[{"scene_id":"s1","source":"generated","url":"https://x/s1.jpg"}]}}}`), &job); err != nil {
		t.Fatal(err)
	}
	r := NewRenderer(s.db, "", "", zap.NewNop()).WithSceneRender(s)
	if err := r.settleStoryboard(ctx, rev, job); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		got := s.db.CreativeVersion.GetX(ctx, rev.ID)
		if got.Status == StatusQueued && stage(got) == StageRender {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	got := s.db.CreativeVersion.GetX(ctx, rev.ID)
	t.Fatalf("the render was not queued: %s %v", got.Status, got.Metadata)
}
