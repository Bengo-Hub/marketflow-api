package creative

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"
)

// Two scene changes on a finished video go into one revision, made together; a change while that
// revision is being drawn or made is refused with a message, never lost (hadia, 2026-12-05: the
// s4 change waited on one revision while the s2 change rendered another).
func TestSceneChangesGatherInOnePendingRevision(t *testing.T) {
	s := NewService(openDB(t), zap.NewNop())
	h := &Handler{svc: s}
	tid := newTenant(t, s.db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	finished, err := s.insertVersion(ctx, tid, b.ID, nil, KindVideoAd, "standard", "1080x1920", map[string]any{},
		map[string]any{"video_kind": VideoPresenter, "voice_accent": "kenyan", metaAudioMode: AudioModeMusicVoice, "voice_used": "Yna"})
	if err != nil {
		t.Fatal(err)
	}
	finished, err = finished.Update().SetStatus(StatusReady).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// No change yet: the change is made on the finished video (a new revision).
	if got, joined, err := h.joinPending(ctx, tid, finished); err != nil || joined || got.ID != finished.ID {
		t.Fatalf("first change: %v %v %v", got.ID, joined, err)
	}
	// The first change made a revision; it copies the parent's settings exactly.
	rev, err := s.ReviseVideoAd(ctx, tid, finished.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Metadata["voice"] != nil || rev.Metadata["voice_accent"] != "kenyan" || rev.Metadata[metaAudioMode] != AudioModeMusicVoice {
		t.Fatalf("revision settings: %v", rev.Metadata)
	}
	meta := copyMap(rev.Metadata)
	meta[metaSceneChanges] = []any{map[string]any{"scene_id": "s4", "stage": ChangeStageVideo}}
	meta["storyboard"] = map[string]any{"stills": []any{map[string]any{"scene_id": "s4", "source": "generated", "url": "https://x/s4.jpg"}}}
	rev, err = rev.Update().SetMetadata(meta).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The second change, on the finished video, joins that revision.
	got, joined, err := h.joinPending(ctx, tid, finished)
	if err != nil || !joined || got.ID != rev.ID {
		t.Fatalf("second change: %v joined %v %v", got.ID, joined, err)
	}
	// While the revision is being made, a change is refused with a message.
	if _, err := rev.Update().SetStatus(StatusRendering).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.joinPending(ctx, tid, finished); !errors.Is(err, ErrConflict) {
		t.Fatalf("change while rendering: %v", err)
	}
	// Once made, the next change starts a new revision of the finished video again.
	if _, err := rev.Update().SetStatus(StatusReady).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if got, joined, err := h.joinPending(ctx, tid, finished); err != nil || joined || got.ID != finished.ID {
		t.Fatalf("after the render: %v %v %v", got.ID, joined, err)
	}
}
