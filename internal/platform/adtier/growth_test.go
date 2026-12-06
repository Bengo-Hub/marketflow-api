package adtier

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

// A Growth plan locks the three Pro features only, and an unread plan shows no locks at all.
func TestLockedGrowthAndUnread(t *testing.T) {
	growth := uuid.New()
	g := &Gate{Ents: func(_ context.Context, tid string) *subscriptions.Entitlements {
		if tid == growth.String() {
			return &subscriptions.Entitlements{Features: []string{AutoOptimise, GoogleImages, AssetUploads}}
		}
		return nil
	}}
	locks := g.Locked(context.Background(), growth)
	if len(locks) != 3 {
		t.Fatalf("growth locks: %v", locks)
	}
	for _, l := range locks {
		if l.Plan != "Pro" {
			t.Errorf("growth should not lock %+v", l)
		}
	}
	if locks := g.Locked(context.Background(), uuid.New()); len(locks) != 0 {
		t.Fatalf("an unread plan shows locks: %v", locks)
	}
}
