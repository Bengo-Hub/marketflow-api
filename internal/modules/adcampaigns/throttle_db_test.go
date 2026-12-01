package adcampaigns

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
)

// The 1 Dec 2026 incident: a USD 15 limit set with USD 13.40 spent and the daily budget raised
// from USD 5 to USD 10. Half of the USD 1.60 left is under Google's lowest daily budget, so the
// campaign is paused at once instead of running on to USD 25.09. The owner's USD 10 is kept and
// comes back when the limit is raised.
func TestThrottleIncidentPausesAndRestoresOnRaise(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("google_ads_customer").
		SetExternalID("2018958413").SetDisplayName("Codevertex").SetStatus("active").SetMetadata(map[string]any{"currency": "USD"}).SaveX(ctx)
	f := &budgetFake{fakeSource: fakeSource{platform: Google, accType: "google_ads_customer"},
		b: Budget{Platform: Google, Active: true, Mode: ModeDaily, Daily: 5, Spent: 13.40, SpendKnown: true, SpendFloor: 1,
			Can: Abilities{Daily: true, Cap: true, End: true, RemoveCap: true}}}
	var reached []BudgetRec
	svc := NewWithSources(db, nil, zap.NewNop(), f).WithBudget(BudgetDeps{Reached: func(_ context.Context, _ uuid.UUID, r BudgetRec) { reached = append(reached, r) }})
	svc.now = func() time.Time { return time.Date(2026, 12, 1, 11, 50, 0, 0, time.UTC) }

	res, err := svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "24538030746", "Codevertex Software Campaign", BudgetChange{Cap: f64(15), Daily: f64(10)}, "admin@shop.test")
	if err != nil || res.Applied == nil || res.Pending == nil {
		t.Fatalf("change: %+v %v", res, err)
	}
	if len(f.toggled) != 1 || f.toggled[0] || len(reached) != 1 || reached[0].Title != "Paused near your total limit" {
		t.Fatalf("not paused near the limit: toggled=%v reached=%+v", f.toggled, reached)
	}
	if !strings.Contains(strings.Join(res.Pending.Points, " "), "pauses the campaign") {
		t.Fatalf("the raise does not say it will be paused: %v", res.Pending.Points)
	}
	if _, err := svc.BudgetAction(ctx, tid, uuid.MustParse(res.Pending.ID), "approve", "admin@shop.test"); err != nil {
		t.Fatal(err)
	}
	if f.b.Daily != 5 || len(f.toggled) != 1 || len(reached) != 1 {
		t.Fatalf("the approved USD 10 reached Google: daily=%v toggled=%v reached=%d", f.b.Daily, f.toggled, len(reached))
	}
	if h := holdOf(svc.reload(ctx, acc), "24538030746"); h.Chosen != 10 || !h.Near || h.ReachedAt == "" {
		t.Fatalf("hold: %+v", h)
	}
	v, err := svc.GetBudget(ctx, tid, Google, acc.ID.String(), "24538030746")
	if err != nil || v.Budget.ChosenDaily != 10 || v.Budget.Daily != 5 {
		t.Fatalf("card: %+v %v", v, err)
	}

	// The limit raised to USD 100: the owner's USD 10 goes to Google.
	res, err = svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "24538030746", "", BudgetChange{Cap: f64(100)}, "admin@shop.test")
	if err != nil || res.Pending == nil {
		t.Fatalf("raise: %+v %v", res, err)
	}
	if _, err := svc.BudgetAction(ctx, tid, uuid.MustParse(res.Pending.ID), "approve", "admin@shop.test"); err != nil {
		t.Fatal(err)
	}
	if f.b.Daily != 10 {
		t.Fatalf("daily not restored: %v", f.b.Daily)
	}
	if h := holdOf(svc.reload(ctx, acc), "24538030746"); h.Chosen != 0 || h.Throttled != 0 || h.Cap != 100 || h.ReachedAt != "" {
		t.Fatalf("hold after the raise: %+v", h)
	}
}

// Near the limit the guard lowers the daily budget as the spend grows, records it on the card, and
// pauses when the daily budget cannot be lowered.
func TestGuardThrottlesThenGivesUp(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("google_ads_customer").
		SetExternalID("2018958413").SetDisplayName("Shop").SetStatus("active").SetMetadata(map[string]any{"currency": "USD"}).SaveX(ctx)
	f := &budgetFake{fakeSource: fakeSource{platform: Google, accType: "google_ads_customer"},
		b: Budget{Platform: Google, Active: true, Mode: ModeDaily, Daily: 30, Spent: 60, SpendKnown: true, SpendFloor: 1,
			Can: Abilities{Daily: true, Cap: true, End: true, RemoveCap: true}}}
	var reached []BudgetRec
	svc := NewWithSources(db, nil, zap.NewNop(), f).WithBudget(BudgetDeps{Reached: func(_ context.Context, _ uuid.UUID, r BudgetRec) { reached = append(reached, r) }})

	// A USD 100 limit with USD 40 left: Google gets USD 20 a day at once, the owner's 30 is kept.
	res, err := svc.ChangeBudget(ctx, tid, Google, acc.ID.String(), "111", "Run ads", BudgetChange{Cap: f64(100)}, "")
	if err != nil || res.Applied == nil || f.b.Daily != 20 || res.Budget.ChosenDaily != 30 {
		t.Fatalf("limit: %+v %v daily=%v", res, err, f.b.Daily)
	}
	if !strings.Contains(strings.Join(res.Applied.Points, " "), "MarketFlow sets USD 20 a day") || len(res.Budget.Notes) == 0 {
		t.Fatalf("the change does not say so: %v %v", res.Applied.Points, res.Budget.Notes)
	}
	g := &Guard{Svc: svc, Logger: zap.NewNop()}
	g.Tick(ctx)
	if len(f.writes) != 1 {
		t.Fatalf("an unchanged spend rewrote the budget: %d writes", len(f.writes))
	}
	f.b.Spent = 70
	g.Tick(ctx)
	if f.b.Daily != 15 || len(f.toggled) != 0 {
		t.Fatalf("not lowered: daily=%v toggled=%v", f.b.Daily, f.toggled)
	}
	n, _ := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindBudgetThrottle)).Count(ctx)
	if n != 1 {
		t.Fatalf("throttle records: %d", n)
	}
	// Google refuses the next lower budget: the campaign is paused, with one notice.
	f.b.Spent, f.fail = 80, errors.New("quota exceeded")
	g.Tick(ctx)
	if len(f.toggled) != 1 || f.toggled[0] || len(reached) != 1 || reached[0].Title != "Paused near your total limit" {
		t.Fatalf("give up: toggled=%v reached=%+v", f.toggled, reached)
	}
	// Under the floor the guard pauses again if switched on without a new limit, quietly.
	f.fail, f.b.Active, f.b.Spent = nil, true, 99.5
	g.Tick(ctx)
	if len(f.toggled) != 2 || len(reached) != 1 {
		t.Fatalf("again: toggled=%v reached=%d", f.toggled, len(reached))
	}
}

// The floor comes from service config in any currency.
func TestThrottleFloorFromConfig(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	svc := NewWithSources(db, nil, zap.NewNop())
	b := Budget{Platform: Google, Currency: "USD", MinDaily: 10}
	if v := svc.throttleFloor(ctx, tid, b); v != 1 {
		t.Fatalf("default Google floor: %v", v)
	}
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyGuardMinDailyPrefix + Google).SetConfigValue("2.5 USD").ExecX(ctx)
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyGuardOverdelivery).SetConfigValue("1.5").ExecX(ctx)
	if v := svc.throttleFloor(ctx, tid, b); v != 2.5 {
		t.Fatalf("tenant floor: %v", v)
	}
	if v := svc.overdelivery(ctx, tid); v != 1.5 {
		t.Fatalf("tenant overdelivery: %v", v)
	}
	// No exchange rate for another currency: MarketFlow's own minimum, which pauses sooner.
	if v := svc.throttleFloor(ctx, tid, Budget{Platform: Google, Currency: "KES", MinDaily: 1300}); v != 1300 {
		t.Fatalf("no rate: %v", v)
	}
}
