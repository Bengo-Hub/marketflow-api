package adtier

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

// The platform owner and demo tenants keep every feature even with no MarketFlow subscription;
// any other tenant gets what its plan lists, and nothing when the plan cannot be read.
func TestGateExemptAndPlan(t *testing.T) {
	owner, lite, unread := uuid.New(), uuid.New(), uuid.New()
	g := &Gate{
		Ents: func(_ context.Context, tid string) *subscriptions.Entitlements {
			if tid == lite.String() {
				return &subscriptions.Entitlements{Features: []string{AutoOptimise}}
			}
			return nil
		},
		Exempt: func(_ context.Context, tid uuid.UUID) bool { return tid == owner },
	}
	ctx := context.Background()
	if locks := g.Locked(ctx, owner); len(locks) != 0 {
		t.Fatalf("exempt tenant has locks: %v", locks)
	}
	if !g.Has(ctx, lite, AutoOptimise) || g.Has(ctx, lite, CrossShare) {
		t.Fatal("a plan tenant gets exactly its plan's features")
	}
	if g.Has(ctx, unread, AutoOptimise) {
		t.Fatal("an unread plan grants nothing")
	}
}
