package creative

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"
)

// A video ad whose script failed (a deploy cut the call to marketflow-ai) is tried again on the
// same version from the script step, with its inputs kept; anything not failed is refused.
func TestRetryVideoAdFailedScript(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	ctx := context.Background()
	tid := tenantRow(t, db, map[string]any{})
	b := newBrief(t, s, tid)
	v, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{Seconds: 30, Language: "mix", PhotoURLs: []string{"https://shop.example.com/a.jpg"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryVideoAd(ctx, tid, v.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("queued video retried: %v", err)
	}
	meta := copyMap(v.Metadata)
	meta["attempts"] = 3
	if err := db.CreativeVersion.UpdateOneID(v.ID).SetStatus(StatusFailed).SetError("the video could not be made right now").
		SetMetadata(meta).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.RetryVideoAd(ctx, tid, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusQueued || got.Error != "" || stage(got) != StageScript || got.Metadata["attempts"] != nil {
		t.Fatalf("after retry: %s %q %v", got.Status, got.Error, got.Metadata)
	}
	if got.Metadata["language"] != "mix" || got.Metadata["seconds"] != float64(30) || len(strs(got.Metadata["photo_urls"])) != 1 {
		t.Fatalf("inputs lost: %v", got.Metadata)
	}
}
