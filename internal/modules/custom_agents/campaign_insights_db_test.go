package custom_agents

import (
	"context"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
)

// The agents read every campaign of the business, the ones made outside MarketFlow included, summed
// over the days and most spend first.
func TestCampaignInsightsCountOutsideCampaigns(t *testing.T) {
	db, tid := proposalsDB(t)
	ctx := context.Background()
	t.Cleanup(func() { _, _ = db.AdMetrics.Delete().Where(admetrics.TenantID(tid)).Exec(ctx) })
	now := time.Now().UTC()
	day := func(back int) time.Time { return now.AddDate(0, 0, -back).Truncate(24 * time.Hour) }
	own := db.Campaign.Create().SetTenantID(tid).SetName("Lotion").SetCampaignType("lead_gen").SetPlatform("meta").SetStatus("active").SaveX(ctx)
	for back := 1; back <= 2; back++ {
		db.AdMetrics.Create().SetTenantID(tid).SetCampaignID(own.ID).SetPlatform("meta").SetDate(day(back)).SetSpend(100).SetLeads(1).SetCurrency("KES").ExecX(ctx)
		db.AdMetrics.Create().SetTenantID(tid).SetPlatform("google").SetExternalCampaignID("24").SetDate(day(back)).SetSpend(200).SetLeads(2).SetCurrency("USD").
			SetRaw(map[string]any{"name": "Forever Nairobi", "status": "ENABLED"}).ExecX(ctx)
	}
	db.AdMetrics.Create().SetTenantID(tid).SetCampaignID(own.ID).SetPlatform("meta").SetDate(day(40)).SetSpend(999).SetCurrency("KES").ExecX(ctx)

	list, err := CampaignInsights(ctx, db, tid, 30, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []CampaignInsight{
		{ID: "24", Name: "Forever Nairobi", Platform: "google", Status: "active", Spend: 400, Currency: "USD", Leads: 4, CPL: 100, Outside: true},
		{ID: own.ID.String(), Name: "Lotion", Platform: "meta", Status: "active", Spend: 200, Currency: "KES", Leads: 2, CPL: 100},
	}
	if len(list) != 2 || list[0] != want[0] || list[1] != want[1] {
		t.Fatalf("got %+v, want %+v", list, want)
	}
}
