package analytics

import (
	"context"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
)

// A campaign made outside MarketFlow is listed on its own. It has no return, because no sale can be
// tied to it, so it never pulls down the totals of our campaigns.
func TestROIListsOutsideCampaignsApart(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	t.Cleanup(func() {
		_, _ = db.AdMetrics.Delete().Where(admetrics.TenantID(tid)).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
	})
	now := time.Now().UTC()
	yday := now.AddDate(0, 0, -1).Truncate(24 * time.Hour)
	own := db.Campaign.Create().SetTenantID(tid).SetName("Lotion").SetCampaignType("lead_gen").SetPlatform("meta").SetStatus("active").SaveX(ctx)
	db.AdMetrics.Create().SetTenantID(tid).SetCampaignID(own.ID).SetPlatform("meta").SetDate(yday).SetSpend(300).SetCurrency("KES").ExecX(ctx)
	db.AdMetrics.Create().SetTenantID(tid).SetPlatform("google").SetExternalCampaignID("24").SetDate(yday).SetSpend(9).SetClicks(540).SetCurrency("USD").
		SetRaw(map[string]any{"name": "Forever Nairobi", "status": "PAUSED"}).ExecX(ctx)

	rep, err := ComputeROI(ctx, db, tid, now.AddDate(0, 0, -30), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Campaigns) != 1 || rep.Totals.Spend != 300 || rep.Currency != "KES" {
		t.Fatalf("campaigns %+v totals %+v currency %s", rep.Campaigns, rep.Totals, rep.Currency)
	}
	if len(rep.Outside) != 1 || rep.Outside[0].Name != "Forever Nairobi" || rep.Outside[0].Clicks != 540 || rep.Outside[0].Spend != 9 {
		t.Fatalf("outside %+v", rep.Outside)
	}
}
