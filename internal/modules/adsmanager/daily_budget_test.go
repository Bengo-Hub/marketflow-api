package adsmanager

import (
	"context"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// A daily boost (owner, 2026-12-08) creates its ad set with daily_budget instead of
// lifetime_budget, and one with no end date waits for funding and goes live like any other.
func TestLaunchDailyBudget(t *testing.T) {
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	g := &fakeGraph{review: []string{"PAUSED"}}
	p := plan(now)
	p.BudgetMode, p.DailyBudget, p.Days, p.Budget, p.End = BudgetDaily, 700, 7, 4900, time.Time{}
	save := func(context.Context, State) error { return nil }
	funded := func(context.Context) (bool, error) { return true, nil }
	ctx := context.Background()

	st, _ := Step(ctx, g, p, State{}, now, funded, save)
	if g.adSetInput.DailyBudget != 70000 || g.adSetInput.LifetimeBudget != 0 || !g.adSetInput.End.IsZero() {
		t.Fatalf("daily ad set input: %+v", g.adSetInput)
	}
	st, _ = Step(ctx, g, p, st, now.Add(ReviewPoll), funded, save)
	if st.Stage != StageLive {
		t.Fatalf("a daily boost with no end date did not go live: %+v", st)
	}
	// A daily boost without its daily amount never reaches Meta.
	bad := plan(now)
	bad.BudgetMode = BudgetDaily
	g2 := &fakeGraph{}
	if st, _ := Step(ctx, g2, bad, State{}, now, funded, save); st.Stage != StageFailed || len(g2.calls) != 0 {
		t.Fatalf("a daily boost with no daily amount must fail first: %+v %v", st, g2.calls)
	}
}

// The quote of a daily boost is its amount times the days; the guards count a month of a boost
// with no end date, and its confirmation code is bound to the mode.
func TestDailyQuoteAndGuards(t *testing.T) {
	in := QuoteInput{AdAccountConnID: "acc", Budget: 700, Days: 7, BudgetMode: "daily"}
	if in.total() != 4900 || in.mode() != BudgetDaily {
		t.Fatalf("daily total %d mode %s", in.total(), in.mode())
	}
	if tot := (QuoteInput{Budget: 4900, Days: 7}); tot.total() != 4900 || tot.mode() != BudgetTotal {
		t.Fatal("a total boost keeps its budget as the total")
	}
	acc := &meta.AdAccount{Currency: "KES", AccountStatus: meta.AccountActive, MinDailyBudget: 10000, FundingSource: "card1"}
	q := BuildQuote(acc, in.total(), in.Days, 0)
	q.BudgetMode, q.DailyBudget = BudgetDaily, in.Budget
	if len(q.Blockers) != 0 || q.spendCap() != 4900 {
		t.Fatalf("a dated daily boost: %+v cap %d", q.Blockers, q.spendCap())
	}
	q.NoEndDate = true
	if q.spendCap() != 700*NoEndSpendDays {
		t.Fatalf("a daily boost with no end counts a month: %d", q.spendCap())
	}
	// KES 50 a day is under Meta's KES 100 minimum (10000 minor units) for 7 days.
	low := BuildQuote(acc, 50*7, 7, 0)
	if len(low.Blockers) == 0 || low.MinBudget != 700 || ceilDiv(low.MinBudget, 7) != 100 {
		t.Fatalf("Meta's daily minimum: %+v", low)
	}
	total := QuoteInput{AdAccountConnID: "acc", Budget: 700, Days: 7}
	open := in
	open.NoEndDate = true
	fp := map[string]bool{boostFingerprint(total, "a"): true, boostFingerprint(in, "a"): true, boostFingerprint(open, "a"): true}
	if len(fp) != 3 {
		t.Fatal("a code for a total boost must not confirm a daily one, nor a dated one an open one")
	}
}
