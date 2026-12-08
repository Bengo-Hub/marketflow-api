package worker

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Rows on the platform's property reach the profile's and the funnel's tenants, and the saved
// summary sits beside the tenant's other metadata keys without replacing them.
func TestSearchConsoleSplitAndSave(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testWorkerPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	defer sqlDB.Close()
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	defer db.Close()
	ctx := context.Background()

	sfx := uuid.NewString()[:8]
	a, b := uuid.New(), uuid.New()
	db.Tenant.Create().SetID(a).SetName("sc-a-" + sfx).SetSlug("sc-a-" + sfx).SetMetadata(map[string]any{"keep": "me"}).ExecX(ctx)
	db.Tenant.Create().SetID(b).SetName("sc-b-" + sfx).SetSlug("sc-b-" + sfx).ExecX(ctx)
	fn := db.Funnel.Create().SetTenantID(b).SetName("offer").SetSlug("sc-offer-" + sfx).SetStatus("published").SaveX(ctx)
	t.Cleanup(func() {
		_ = db.Funnel.DeleteOneID(fn.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(a).Exec(ctx)
		_ = db.Tenant.DeleteOneID(b).Exec(ctx)
	})

	j := NewSearchConsoleDaily(db, nil, nil, "https://marketflow.example.com", zap.NewNop())
	rows := []google.SCRow{
		{Keys: []string{"aloe", "https://marketflow.example.com/p/sc-a-" + sfx}, Impressions: 10},
		{Keys: []string{"offer", "https://marketflow.example.com/f/sc-offer-" + sfx}, Impressions: 5},
		{Keys: []string{"home", "https://marketflow.example.com/"}, Impressions: 50},
	}
	by, err := j.splitPlatformRows(ctx, rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(by[a]) != 1 || by[a][0].Keys[0] != "aloe" || len(by[b]) != 1 || by[b][0].Keys[0] != "offer" || len(by) != 2 {
		t.Fatalf("split %+v", by)
	}
	s := SearchTermsSummary{UpdatedAt: time.Now().UTC(), Start: "2026-11-06", End: "2026-12-04",
		Property: "sc-domain:example.com", Terms: TopSearchTerms(by[a], 50)}
	if err := j.save(ctx, a, s); err != nil {
		t.Fatal(err)
	}
	got := db.Tenant.GetX(ctx, a).Metadata
	if got["keep"] != "me" {
		t.Fatalf("another key was lost: %v", got)
	}
	sc, _ := got[SearchConsoleMetaKey].(map[string]any)
	terms, _ := sc["terms"].([]any)
	if sc["property"] != "sc-domain:example.com" || len(terms) != 1 {
		t.Fatalf("summary %v", sc)
	}
}
