package adcampaigns

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

// One Run ads plan with a Google and a TikTok part: after 48 hours, Google's results cost five
// times TikTok's, so 30% of Google's daily budget moves to TikTok (the total unchanged), both
// records carry Undo, the owner is told once, and the run does not move again within 48 hours.
// A raise TikTok refuses puts Google's lower back.
func TestRebalanceMovesBudgetToTheCheaperPlatform(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	gacc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("google_ads_customer").
		SetExternalID("2018958413").SetStatus("active").SetMetadata(map[string]any{"currency": "KES"}).SaveX(ctx)
	tacc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("tiktok").SetAccountType("tiktok_advertiser").
		SetExternalID("7123").SetStatus("active").SetMetadata(map[string]any{"currency": "KES"}).SaveX(ctx)
	can := Abilities{Daily: true, Cap: true, End: true, RemoveCap: true}
	g := &budgetFake{fakeSource: fakeSource{platform: Google, accType: "google_ads_customer"},
		b: Budget{Platform: Google, Active: true, Mode: ModeDaily, Daily: 1000, Spent: 1000, SpendKnown: true, SpendFloor: 1, Can: can, Today: "2026-12-01"}}
	tk := &budgetFake{fakeSource: fakeSource{platform: TikTok, accType: "tiktok_advertiser"},
		b: Budget{Platform: TikTok, Active: true, Mode: ModeDaily, Daily: 500, Spent: 1000, SpendKnown: true, SpendFloor: 1.05, Can: can, Today: "2026-12-01"}}
	var moved []Move
	svc := NewWithSources(db, nil, zap.NewNop(), g, tk).WithBudget(BudgetDeps{Moved: func(_ context.Context, _ uuid.UUID, m Move) { moved = append(moved, m) }})
	svc.now = func() time.Time { return now }

	start, end := now.AddDate(0, 0, -3), now.AddDate(0, 0, 4)
	mk := func(platform string, accID uuid.UUID, md map[string]any) *ent.Campaign {
		md["run_key"] = "run-1"
		return db.Campaign.Create().SetTenantID(tid).SetName("Run ads " + platform).SetPlatform(platform).SetStatus("active").
			SetConnectedAccountID(accID).SetStartDate(start).SetEndDate(end).SetMetadata(md).SaveX(ctx)
	}
	gc := mk(Google, gacc.ID, map[string]any{"google": map[string]any{"campaign_resource": "customers/2018958413/campaigns/111"}})
	tc := mk(TikTok, tacc.ID, map[string]any{"tiktok": map[string]any{"campaign_id": "222"}})
	t.Cleanup(func() {
		_, _ = db.Lead.Delete().Where(lead.TenantID(tid)).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
	})
	leads := func(c *ent.Campaign, n int) {
		for i := 0; i < n; i++ {
			db.Lead.Create().SetTenantID(tid).SetSource(c.Platform).SetCampaignID(c.ID).ExecX(ctx)
		}
	}
	leads(gc, 2)  // KES 500 a lead
	leads(tc, 10) // KES 100 a lead

	// Not yet 48 hours live: nothing is read or moved.
	if liveLongEnough([]*ent.Campaign{gc, tc}, start.Add(47*time.Hour)) {
		t.Fatal("a run under 48 hours must wait")
	}

	m, err := svc.Rebalance(ctx, tid, []*ent.Campaign{gc, tc})
	if err != nil || m == nil {
		t.Fatalf("move: %+v %v", m, err)
	}
	if g.b.Daily != 700 || tk.b.Daily != 800 || m.FromAmount != 300 || m.ToAmount != 300 {
		t.Fatalf("budgets google %v tiktok %v move %+v", g.b.Daily, tk.b.Daily, m)
	}
	if !m.From.CanUndo || !m.To.CanUndo || !strings.HasPrefix(m.From.Title, "Moved to TikTok") || !strings.HasPrefix(m.To.Title, "Moved from Google Ads") ||
		!strings.Contains(m.From.Points[0], "Why: cost per result 500 (Google Ads) against 100 (TikTok)") || len(moved) != 1 {
		t.Fatalf("records %+v / %+v moved %d", m.From, m.To, len(moved))
	}
	rows := db.Campaign.Query().Where(campaign.TenantID(tid)).AllX(ctx)
	if !recentlyMoved(rows, now.Add(47*time.Hour), 48*time.Hour) || recentlyMoved(rows, now.Add(49*time.Hour), 48*time.Hour) {
		t.Fatal("a run moves at most once per ads.rebalance.every")
	}

	// TikTok refuses the raise: Google's lower is put back and the error comes back.
	tk.fail = errors.New("Budget should be at least 105% of the spend")
	if _, err := svc.Rebalance(ctx, tid, []*ent.Campaign{gc, tc}); err == nil {
		t.Fatal("a refused raise must come back as an error")
	}
	if g.b.Daily != 700 || len(moved) != 1 {
		t.Fatalf("after the refused raise Google must be back at its value: %v (moved %d)", g.b.Daily, len(moved))
	}

	// A paused part: nothing is judged.
	tk.fail, tk.b.Active = nil, false
	if m, err := svc.Rebalance(ctx, tid, []*ent.Campaign{gc, tc}); m != nil || err != nil {
		t.Fatalf("paused part: %+v %v", m, err)
	}
}

// The move size: 30% of a daily budget (never under the platform's daily minimum), or of what is
// left of a lifetime budget (kept over the platform's floor on the spend); unlike budgets do not
// move.
func TestMoveSize(t *testing.T) {
	can := Abilities{Daily: true, Cap: true}
	amt, ch, ok := moveSize(Budget{Mode: ModeDaily, Daily: 1000, MinDaily: 800, Can: can}, Budget{Mode: ModeDaily, Can: can})
	if !ok || amt != 200 || *ch.Daily != 800 {
		t.Fatalf("daily: %v %+v %v", amt, ch, ok)
	}
	amt, ch, ok = moveSize(Budget{Mode: ModeTotal, Cap: 7000, Spent: 2000, SpendFloor: 1.05, Can: can}, Budget{Mode: ModeTotal, Cap: 3000, Can: can})
	if !ok || amt != 1500 || *ch.Cap != 5500 {
		t.Fatalf("total: %v %+v %v", amt, ch, ok)
	}
	if _, _, ok := moveSize(Budget{Mode: ModeDaily, Daily: 1000, Can: can}, Budget{Mode: ModeTotal, Cap: 3000, Can: can}); ok {
		t.Fatal("a daily and a lifetime budget must not move")
	}
}
