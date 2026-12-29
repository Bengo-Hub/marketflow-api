package adcampaigns

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

// budgetFake is a platform with a daily budget and no total limit of its own (like Google's daily
// budget campaigns): MarketFlow holds the limit.
type budgetFake struct {
	fakeSource
	mu     sync.Mutex
	b      Budget
	writes []BudgetChange
	fail   error
}

func (f *budgetFake) ReadBudget(context.Context, *ent.ConnectedAccount, string) (Budget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.b
	b.Notes = nil
	return b, nil
}

func (f *budgetFake) WriteBudget(_ context.Context, _ *ent.ConnectedAccount, _ string, _ Budget, ch BudgetChange) (BudgetChange, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return BudgetChange{}, f.fail
	}
	f.writes = append(f.writes, ch)
	if ch.Daily != nil {
		f.b.Daily = *ch.Daily
	}
	if ch.EndDate != nil {
		f.b.EndDate = *ch.EndDate
	}
	return BudgetChange{Cap: ch.Cap}, nil // the platform has no total limit
}

func (f *budgetFake) SetActive(_ context.Context, _ *ent.ConnectedAccount, _ string, active bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.toggled = append(f.toggled, active)
	f.b.Active = active
	return nil
}

func (f *budgetFake) End(context.Context, *ent.ConnectedAccount, string) error { return nil }

func budgetDB(t *testing.T) (*ent.Client, uuid.UUID) {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("BG " + tid.String()).SetSlug("bg-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
		_ = db.Close()
	})
	return db, tid
}

// Lowering applies at once with Undo; a raise waits, is approved once (a second approval does
// nothing), and the Run ads cap refuses a raise that would let the campaign spend more.
func TestBudgetLowerNowRaiseWaitsForApproval(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("google_ads_customer").
		SetExternalID("2018958413").SetDisplayName("Shop").SetStatus("active").SetMetadata(map[string]any{"currency": "USD"}).SaveX(ctx)
	f := &budgetFake{fakeSource: fakeSource{platform: Google, accType: "google_ads_customer"},
		b: Budget{Platform: Google, Active: true, Mode: ModeDaily, Daily: 20, Spent: 50, SpendKnown: true, SpendFloor: 1,
			Can: Abilities{Daily: true, Cap: true, End: true, RemoveCap: true}}}
	var notified []BudgetRec
	svc := NewWithSources(db, nil, zap.NewNop(), f).WithBudget(BudgetDeps{Notify: func(_ context.Context, _ uuid.UUID, r BudgetRec) { notified = append(notified, r) }})
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	f64 := func(v float64) *float64 { return &v }
	str := func(v string) *string { return &v }

	// A limit where there was none, and a lower daily budget: both lower spend, so they apply now.
	res, err := svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "111", "Run ads", BudgetChange{Daily: f64(15), Cap: f64(300), EndDate: str("2026-12-20")}, "owner@shop.test")
	if err != nil || res.Applied == nil || res.Pending != nil {
		t.Fatalf("lower: %+v %v", res, err)
	}
	if res.Budget.Cap != 300 || res.Budget.CapBy != ByMarketFlow || res.Budget.Daily != 15 || res.Budget.EndDate != "2026-12-20" {
		t.Fatalf("after lower: %+v", res.Budget)
	}
	if !res.Applied.CanUndo || res.Applied.Status != RecApplied {
		t.Fatalf("applied record: %+v", res.Applied)
	}

	// A higher daily budget and a later end wait for approval.
	res, err = svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "111", "Run ads", BudgetChange{Daily: f64(25), EndDate: str("2026-12-31")}, "owner@shop.test")
	if err != nil || res.Pending == nil || res.Applied != nil || len(notified) != 1 {
		t.Fatalf("raise: %+v %v notified=%d", res, err, len(notified))
	}
	if f.b.Daily != 15 {
		t.Fatalf("a raise was written before approval: %v", f.b.Daily)
	}
	id := uuid.MustParse(res.Pending.ID)
	rec, err := svc.BudgetAction(ctx, tid, id, "approve", "admin@shop.test")
	if err != nil || rec.Status != RecApplied || f.b.Daily != 25 || f.b.EndDate != "2026-12-31" {
		t.Fatalf("approve: %+v %v daily=%v end=%v", rec, err, f.b.Daily, f.b.EndDate)
	}
	if _, err := svc.BudgetAction(ctx, tid, id, "approve", "admin@shop.test"); !errors.Is(err, ErrNotNow) {
		t.Fatalf("second approve: %v", err)
	}
	// Undo puts the earlier values back without an approval.
	rec, err = svc.BudgetAction(ctx, tid, id, "undo", "admin@shop.test")
	if err != nil || rec.Status != RecUndone || f.b.Daily != 15 || f.b.EndDate != "2026-12-20" {
		t.Fatalf("undo: %+v %v daily=%v", rec, err, f.b.Daily)
	}

	// The Run ads cap (USD 200 here) refuses a limit above it.
	db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{"run_ads": map[string]any{"total_cap": 200, "amounts_currency": "USD"}}).ExecX(ctx)
	_, err = svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "111", "", BudgetChange{Cap: f64(0)}, "owner@shop.test")
	var be *BudgetError
	if !errors.As(err, &be) || be.Code != "over_run_ads_cap" {
		t.Fatalf("over the Run ads cap: %v", err)
	}
	// A limit at or under the spend is refused.
	if _, err := svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "111", "", BudgetChange{Cap: f64(40)}, ""); !errors.As(err, &be) || be.Code != "invalid_budget" {
		t.Fatalf("limit under spend: %v", err)
	}

	// The view lists the records, newest first.
	v, err := svc.GetBudget(ctx, tid, Google, acc.ID.String(), "111")
	if err != nil || len(v.Changes) != 2 || v.Budget.Cap != 300 || v.RunAdsCap != 200 {
		t.Fatalf("view: %+v %v", v, err)
	}
}

// The guard pauses a campaign once the spend reaches the limit MarketFlow holds, tells the owner
// once, pauses again quietly if it is switched back on, and backs off after a failed read.
func TestGuardPausesAtTheLimitOnce(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("google_ads_customer").
		SetExternalID("2018958413").SetDisplayName("Shop").SetStatus("active").SetMetadata(map[string]any{"currency": "USD"}).SaveX(ctx)
	f := &budgetFake{fakeSource: fakeSource{platform: Google, accType: "google_ads_customer"},
		b: Budget{Platform: Google, Active: true, Mode: ModeDaily, Daily: 20, Spent: 50, SpendKnown: true, SpendFloor: 1,
			Can: Abilities{Daily: true, Cap: true, End: true, RemoveCap: true}}}
	var reached []BudgetRec
	svc := NewWithSources(db, nil, zap.NewNop(), f).WithBudget(BudgetDeps{Reached: func(_ context.Context, _ uuid.UUID, r BudgetRec) { reached = append(reached, r) }})
	cap := 100.0
	if _, err := svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "111", "Run ads", BudgetChange{Cap: &cap}, ""); err != nil {
		t.Fatal(err)
	}
	g := &Guard{Svc: svc, Logger: zap.NewNop()}
	g.Tick(ctx)
	if len(f.toggled) != 0 {
		t.Fatalf("paused under the limit: %v", f.toggled)
	}
	f.b.Spent = 100.2
	g.Tick(ctx)
	if len(f.toggled) != 1 || f.toggled[0] || len(reached) != 1 || reached[0].Kind != KindBudgetReached {
		t.Fatalf("at the limit: toggled=%v reached=%d", f.toggled, len(reached))
	}
	// Switched back on without a new limit: paused again, no second notice.
	f.b.Active = true
	g.Tick(ctx)
	if len(f.toggled) != 2 || len(reached) != 1 {
		t.Fatalf("again: toggled=%v reached=%d", f.toggled, len(reached))
	}
	// Already paused: nothing to do.
	g.Tick(ctx)
	if len(f.toggled) != 2 {
		t.Fatalf("paused campaign touched: %v", f.toggled)
	}
	h := holdOf(svc.reload(ctx, acc), "111")
	if h.ReachedAt == "" || h.Cap != 100 {
		t.Fatalf("hold: %+v", h)
	}

	// A hold waiting after failed reads is left alone, until the account is connected again.
	f.b.Active, h.Near, h.NextAt = true, false, svc.now().Add(5*time.Hour).UTC().Format(time.RFC3339)
	keep := func(connectedAt time.Time) {
		if err := patchMetadata(ctx, db, acc.ID, map[string]any{holdKey("111"): h, "connected_at": connectedAt.UTC().Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
	}
	keep(svc.now().Add(-24 * time.Hour))
	g.Tick(ctx)
	if len(f.toggled) != 2 {
		t.Fatalf("checked while waiting: %v", f.toggled)
	}
	keep(svc.now().Add(-time.Minute))
	g.Tick(ctx)
	if len(f.toggled) != 3 || f.toggled[2] {
		t.Fatalf("not checked after the reconnect: %v", f.toggled)
	}
}
