package planroom

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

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
	counters := Counters(db, nil)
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

// max_leads counts the leads of the current billing period only, so it starts again when the
// period rolls over; an unknown period counts nothing (fail open).
func TestLeadCounterCountsThePeriod(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	if _, err := db.Tenant.Create().SetID(tid).SetName("leads " + tid.String()).SetSlug("leads-" + tid.String()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-48 * time.Hour)
	db.Lead.Create().SetTenantID(tid).SetCreatedAt(start.Add(-time.Hour)).SaveX(ctx) // last period
	db.Lead.Create().SetTenantID(tid).SetCreatedAt(start.Add(time.Hour)).SaveX(ctx)
	db.Lead.Create().SetTenantID(tid).SaveX(ctx)

	known := Counters(db, func(context.Context, string) (time.Time, bool) { return start, true })
	if n, err := known[MaxLeads](ctx, tid); err != nil || n != 2 {
		t.Fatalf("leads this period: %d %v", n, err)
	}
	unknown := Counters(db, func(context.Context, string) (time.Time, bool) { return time.Time{}, false })
	if n, err := unknown[MaxLeads](ctx, tid); err != nil || n != 0 {
		t.Fatalf("unknown period counts nothing: %d %v", n, err)
	}
}

// Owner, 2026-12-02: plan.max_leads.mode is service_config, the platform row with a tenant
// override. block_all refuses a public lead at the limit too; warn_public (default) keeps it.
func TestLeadsModeFromServiceConfig(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tid, other := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{tid, other} {
		if _, err := db.Tenant.Create().SetID(id).SetName("mode " + id.String()).SetSlug("mode-" + id.String()).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	o := &Overage{DB: db, Limit: fixedLimit(1, true, true), Count: fixedCount(1, nil)}
	if got := o.LeadsMode(ctx, tid); got != ModeWarnPublic {
		t.Fatalf("default mode: %s", got)
	}
	if err := db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyLeadsMode).SetConfigValue("block_all").
		SetConfigType("string").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if got := o.LeadsMode(ctx, tid); got != ModeBlockAll {
		t.Fatalf("tenant override: %s", got)
	}
	if got := o.LeadsMode(ctx, other); got != ModeWarnPublic {
		t.Fatalf("another tenant keeps the default: %s", got)
	}
	if block, over, _ := (LeadLimit{O: o}).NewLead(ctx, tid, false); !block || !over {
		t.Fatalf("block_all refuses a public lead at the limit: %v %v", block, over)
	}
}
