package planroom

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/migrate"
)

const testPostgresDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

func openTestDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Schema.Create(context.Background(), schema.WithDir(migrate.Dir)); err != nil {
		t.Fatalf("schema create: %v", err)
	}
	return db
}

// The counters count only what still takes a slot: removed rows (completed or failed campaigns,
// archived funnels, switched-off sequences), platform templates and other tenants' rows are left
// out.
func TestCountersCountOnlyLiveOwnRows(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tid, other := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{tid, other} {
		if _, err := db.Tenant.Create().SetID(id).SetName("room " + id.String()).SetSlug("room-" + id.String()).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range []string{"draft", "active", "paused", "completed", "failed"} {
		db.Campaign.Create().SetTenantID(tid).SetName("c " + st).SetStatus(st).SaveX(ctx)
	}
	db.Campaign.Create().SetTenantID(tid).SetName("template").SetScope("platform").SaveX(ctx)
	db.Campaign.Create().SetTenantID(other).SetName("theirs").SaveX(ctx)

	for i, st := range []string{"draft", "published", "archived"} {
		db.Funnel.Create().SetTenantID(tid).SetName("f").SetSlug("f-" + tid.String() + "-" + string(rune('a'+i))).SetStatus(st).SaveX(ctx)
	}

	steps := []map[string]any{}
	db.NurtureSequence.Create().SetTenantID(tid).SetName("on").SetTriggerEvent("lead.created").SetSteps(steps).SaveX(ctx)
	db.NurtureSequence.Create().SetTenantID(tid).SetName("off").SetTriggerEvent("lead.created").SetSteps(steps).SetActive(false).SaveX(ctx)
	db.NurtureSequence.Create().SetTenantID(tid).SetName("tpl").SetTriggerEvent("lead.created").SetSteps(steps).SetScope("platform").SaveX(ctx)

	db.Contact.Create().SetTenantID(tid).SetEmail("a@example.com").SaveX(ctx)
	db.Contact.Create().SetTenantID(tid).SetEmail("b@example.com").SaveX(ctx)
	db.Contact.Create().SetTenantID(other).SetEmail("c@example.com").SaveX(ctx)

	want := map[string]int{MaxCampaigns: 3, MaxFunnels: 2, MaxSequences: 1, MaxContacts: 2}
	counters := Counters(db)
	for key, n := range want {
		got, err := counters[key](ctx, tid)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if got != n {
			t.Errorf("%s: got %d, want %d", key, got, n)
		}
	}
}
