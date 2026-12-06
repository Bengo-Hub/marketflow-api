package marketingos

import (
	"context"
	"slices"
	"testing"

	"go.uber.org/zap"
)

// The platform tenant owns every shared (scope platform) knowledge row, the Forever products
// included. They are not what it sells: on 2026-12-06 Codevertex, a software business, was offered
// an "Aloe Sunscreen SPF 30" poster. Entries no longer sold or only suggested are left out too.
func TestContextOfferingsAreTheTenantsOwnLiveEntries(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	add := func(title, scope string, meta map[string]any) {
		db.KnowledgeBaseEntry.Create().SetTenantID(tid).SetScope(scope).SetCategory("product").
			SetTitle(title).SetContent(title).SetMetadata(meta).ExecX(ctx)
	}
	add("POS System", "tenant", map[string]any{"source": "website"})
	add("Hand written service", "tenant", nil)
	add("Aloe Sunscreen SPF 30", "platform", map[string]any{})
	add("Old router", "tenant", map[string]any{"source": "inventory", "stale": true})
	add("Suggested thing", "tenant", map[string]any{"suggested": true})

	got, err := NewService(db, nil, zap.NewNop()).Context(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Hand written service", "POS System"}; !slices.Equal(got.Offerings, want) {
		t.Fatalf("offerings = %q, want %q", got.Offerings, want)
	}
}
