package publishing

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// signalReframer reports each asset it was asked for on a channel (prewarm runs in a goroutine).
type signalReframer struct{ asked chan string }

func (s *signalReframer) Vertical(_ context.Context, _, assetID string) (Video, string, error) {
	s.asked <- assetID
	return Video{}, "", ErrReframePending
}

// Prewarm starts the copy for a landscape or square video only, and only when reframing is on.
func TestPrewarmStartsTheCopyForLandscapeOnly(t *testing.T) {
	rf := &signalReframer{asked: make(chan string, 4)}
	h := &Handler{Store: &EntStore{CanReframe: true}, Logger: zap.NewNop(), Reframer: rf}
	tid, landscape, portrait := uuid.New(), uuid.New(), uuid.New()

	h.prewarm(tid, portrait, Video{Width: 1080, Height: 1920})
	h.prewarm(tid, landscape, Video{Width: 1920, Height: 1080})
	select {
	case got := <-rf.asked:
		if got != landscape.String() {
			t.Fatalf("asked for %s, want the landscape video", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the landscape video's copy was not started")
	}
	select {
	case got := <-rf.asked:
		t.Fatalf("unexpected second start for %s", got)
	case <-time.After(100 * time.Millisecond):
	}

	off := &Handler{Store: &EntStore{CanReframe: false}, Logger: zap.NewNop(), Reframer: rf}
	off.prewarm(tid, landscape, Video{Width: 1920, Height: 1080})
	select {
	case <-rf.asked:
		t.Fatal("started a copy with reframing off")
	case <-time.After(100 * time.Millisecond):
	}
}

// A pending post waiting for its copy reads as preparing; once uploading it does not.
func TestViewPreparing(t *testing.T) {
	row := &ent.PublishJob{ID: uuid.New(), Status: StatusPending, Platform: TikTok,
		Metadata: map[string]any{"upload": map[string]any{"reframe_since": "2026-12-01T21:48:50Z", "reframe_waits": 3.0}}}
	if !view(row).Preparing {
		t.Fatal("pending with reframe_since should be preparing")
	}
	row.Status = StatusUploading
	if view(row).Preparing {
		t.Fatal("an uploading post is not preparing")
	}
	row.Status, row.Metadata = StatusPending, map[string]any{}
	if view(row).Preparing {
		t.Fatal("a pending post with no copy wait is not preparing")
	}
}
