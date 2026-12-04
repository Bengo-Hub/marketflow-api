package creative

import (
	"context"
	"testing"

	"go.uber.org/zap"
)

// A ready style from a resource pool is free: a version whose remix came from a pool is not
// counted toward the plan's monthly remixes; a remix read from a link still is.
func TestPoolRemixIsNotCountedAgainstTheMonth(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	mk := func(meta map[string]any) {
		v, err := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "A jar", Format: "1080x1080"})
		if err != nil {
			t.Fatal(err)
		}
		m := copyMap(v.Metadata)
		for k, val := range meta {
			m[k] = val
		}
		db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(m).ExecX(ctx)
	}
	mk(map[string]any{metaRemix: map[string]any{"format": "from a link"}})
	mk(map[string]any{metaRemix: map[string]any{"format": "pour demo"}, metaRemixSource: "pool:nectar-pour"})
	mk(map[string]any{})
	n, err := s.RemixesUsed(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("remixes used = %d, want 1 (the pool style is free)", n)
	}
}
