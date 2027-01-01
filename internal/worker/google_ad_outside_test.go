package worker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/campaigns"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/bengobox/marketflow-api/internal/platform/adfigures"
)

// The campaigns a business made in Google Ads itself are stored beside our own, a second read
// replaces their days, and our own campaign on the same account is not stored twice.
func TestGoogleCampaignsMadeOutside(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "google-outside")
	t.Cleanup(func() {
		_, _ = db.AdMetrics.Delete().Where(admetrics.TenantID(tid)).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
	})
	now := time.Now().UTC()
	d1, d2 := now.AddDate(0, 0, -2).Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly)
	cost, status := "9370000", "ENABLED"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if q := string(b); !strings.Contains(q, "campaign.status != 'REMOVED'") || strings.Contains(q, "resource_name = ") {
			t.Errorf("query %s", q)
		}
		day := func(id, name, date, cost string, clicks string) string {
			return `{"campaign":{"id":"` + id + `","name":"` + name + `","status":"` + status + `","advertisingChannelType":"PERFORMANCE_MAX"},"segments":{"date":"` +
				date + `"},"metrics":{"impressions":"5176","clicks":"` + clicks + `","conversions":1,"costMicros":"` + cost + `"}}`
		}
		_, _ = w.Write([]byte(`{"results":[` + strings.Join([]string{
			day("7", "Ours", d2, "1000000", "3"),
			day("24", "Forever Nairobi", d2, cost, "540"),
			day("24", "Forever Nairobi", d1, "19290000", "599"),
		}, ",") + `]}`))
	}))
	defer srv.Close()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType(googleads.AccountType).SetExternalID("55").
		SetDisplayName("Ads").SetStatus("active").SetMetadata(map[string]any{"currency": "USD"}).SaveX(ctx)
	own := db.Campaign.Create().SetTenantID(tid).SetName("Ours").SetCampaignType("lead_gen").SetPlatform("google").SetStatus("active").
		SetConnectedAccountID(acc.ID).SetMetadata(map[string]any{"google": map[string]any{"campaign_resource": "customers/55/campaigns/7"}}).SaveX(ctx)
	j := &GoogleAdMetrics{db: db, hc: srv.Client(), base: srv.URL, now: time.Now, logger: zap.NewNop()}
	ads := google.AdsFromSettings(srv.Client(), nil, "tok")
	ads.Base = srv.URL

	read := func() []*ent.AdMetrics {
		t.Helper()
		if err := j.storeOutside(ctx, acc, ads); err != nil {
			t.Fatal(err)
		}
		return db.AdMetrics.Query().Where(admetrics.TenantID(tid)).Order(ent.Desc(admetrics.FieldDate)).AllX(ctx)
	}
	read()
	cost, status = "9500000", "PAUSED"
	rows := read()
	if len(rows) != 2 {
		t.Fatalf("%d rows, want the two days of the outside campaign: %+v", len(rows), rows)
	}
	if r := rows[0]; r.ExternalCampaignID != "24" || r.Spend != 9.5 || r.Clicks != 540 || r.Leads != 1 || r.Currency != "USD" ||
		r.Raw["name"] != "Forever Nairobi" || r.Date.Format(time.DateOnly) != d2 {
		t.Fatalf("newest day %+v", r)
	}

	// The report sums the days and says the campaign's newest name and status.
	list, err := adfigures.Outside(ctx, db, tid, now.AddDate(0, 0, -30), now)
	if err != nil || len(list) != 1 {
		t.Fatalf("outside %+v %v", list, err)
	}
	if c := list[0]; c.Name != "Forever Nairobi" || c.Status != "paused" || c.Clicks != 1139 || c.Results != 2 ||
		c.Spend < 28.78 || c.Spend > 28.80 || c.Currency != "USD" || c.CostPerResult < 14.39 || c.CostPerResult > 14.40 {
		t.Fatalf("outside campaign %+v", c)
	}

	// Our own campaign's days do not clash with them, and leave with the campaign.
	if err := j.write(ctx, own, "USD", []google.CampaignDay{{Date: rows[0].Date, CampaignResult: google.CampaignResult{ID: "7", Cost: 1}}}); err != nil {
		t.Fatal(err)
	}
	if err := campaigns.PurgeRecord(ctx, db, tid, own.ID); err != nil {
		t.Fatal(err)
	}
	if n := db.AdMetrics.Query().Where(admetrics.TenantID(tid)).CountX(ctx); n != 2 {
		t.Fatalf("%d rows after our campaign was deleted, want the outside two", n)
	}

	// An account the business hid is not read at all.
	db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{adaccounts.TenantKey: map[string]any{
		adaccounts.Google: map[string]any{"hidden": []any{"55"}}}}).ExecX(ctx)
	if hidden, err := accountHidden(ctx, db, acc); err != nil || !hidden {
		t.Fatalf("hidden %v: %v", hidden, err)
	}
	eachAdAccount(ctx, db, googleads.AccountType, zap.NewNop(), func(a *ent.ConnectedAccount) error {
		if a.ID == acc.ID {
			t.Error("the hidden account was read")
		}
		return nil
	})
}
