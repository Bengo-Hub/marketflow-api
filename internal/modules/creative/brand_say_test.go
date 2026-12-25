package creative

import (
	"context"
	"strings"
	"testing"
)

// How the brand is said comes from the tenant's profile, evened out and capped; no setting sends
// nothing.
func TestBrandSayFor(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := newTenant(t, db)
	db.Tenant.Create().SetID(tid).SetName("Codevertex").SetSlug("brand-say-" + tid.String()).
		SetMetadata(map[string]any{BrandSayKey: "  Code-ver-tex  "}).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(context.Background()) })
	if got := brandSayFor(ctx, db, tid); got != "Code-ver-tex" {
		t.Fatalf("brand say = %q", got)
	}
	db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{BrandSayKey: strings.Repeat("ab ", 40)}).ExecX(ctx)
	if got := brandSayFor(ctx, db, tid); len([]rune(got)) > maxBrandSay {
		t.Fatalf("not capped: %d runes", len([]rune(got)))
	}
	other := newTenant(t, db)
	if got := brandSayFor(ctx, db, other); got != "" {
		t.Fatalf("no tenant row: %q", got)
	}
}
