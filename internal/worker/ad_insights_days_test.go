package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// metaDays answers the two reads of a campaign: its past days, and today.
type metaDays struct {
	past, today string
	pastStatus  int
	query       []string
}

func (m *metaDays) client(t *testing.T) *meta.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("date_preset") == "today" {
			_, _ = w.Write([]byte(m.today))
			return
		}
		m.query = append(m.query, r.URL.Query().Get("time_range"))
		if m.pastStatus != 0 {
			w.WriteHeader(m.pastStatus)
		}
		_, _ = w.Write([]byte(m.past))
	}))
	t.Cleanup(srv.Close)
	return meta.NewClient("").WithBaseURL(srv.URL)
}

func metaCampaign(t *testing.T, db *ent.Client, tid uuid.UUID) *ent.Campaign {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = db.AdMetrics.Delete().Where(admetrics.TenantID(tid)).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
	})
	return db.Campaign.Create().SetTenantID(tid).SetName("Leads").SetCampaignType("lead_gen").SetPlatform("meta").
		SetStatus("active").SetCurrency("USD").SetMetaCampaignID("mc7").SaveX(ctx)
}

// Just after midnight in Nairobi it is still the day before in UTC. The new day's first hours get
// their own row, and the full figures of the day before stay.
func TestMetaDaysKeepTheAccountsOwnDate(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	c := metaCampaign(t, db, seedTenant(t, db, "metadays"))
	m := &metaDays{
		past: `{"data":[{"campaign_id":"mc7","date_start":"2026-12-08","impressions":"2100","spend":"3.40","account_currency":"USD",
			"actions":[{"action_type":"lead","value":"9"}]}]}`,
		today: `{"data":[{"campaign_id":"mc7","date_start":"2026-12-09","impressions":"49","spend":"0.02","account_currency":"USD"}]}`,
	}
	a := NewAdInsights(db, time.Hour, nil, zap.NewNop())
	a.meta = m.client(t)
	now := time.Date(2026, 12, 8, 22, 10, 0, 0, time.UTC)
	for range 2 {
		if n, err := a.storeDays(ctx, c, "tok", "mc7", now); err != nil || n != 2 {
			t.Fatalf("stored %d: %v", n, err)
		}
	}
	if m.query[0] != `{"since":"2026-11-03","until":"2026-12-08"}` {
		t.Errorf("asked for %s", m.query[0])
	}
	rows := db.AdMetrics.Query().Where(admetrics.CampaignID(c.ID)).Order(ent.Asc(admetrics.FieldDate)).AllX(ctx)
	if len(rows) != 2 {
		t.Fatalf("one row per day: %+v", rows)
	}
	if d := rows[0]; d.Date.Format(time.DateOnly) != "2026-12-08" || d.Impressions != 2100 || d.Leads != 9 {
		t.Errorf("the full day was overwritten: %+v", d)
	}
	if d := rows[1]; d.Date.Format(time.DateOnly) != "2026-12-09" || d.Impressions != 49 {
		t.Errorf("the new day: %+v", d)
	}

	// With nothing shown today no row of zeros is written, and a failed read of the past keeps today's.
	m.past, m.today = `{"data":[]}`, `{"data":[]}`
	if n, err := a.storeDays(ctx, c, "tok", "mc7", now); err != nil || n != 0 {
		t.Errorf("nothing shown: %d %v", n, err)
	}
	m.past, m.pastStatus = `{"error":{"message":"busy"}}`, 400
	m.today = `{"data":[{"campaign_id":"mc7","date_start":"2026-12-09","impressions":"60","spend":"0.03"}]}`
	if n, err := a.storeDays(ctx, c, "tok", "mc7", now); err == nil || n != 1 {
		t.Errorf("a failed read is reported and today's figures are kept: %d %v", n, err)
	}
	rows = db.AdMetrics.Query().Where(admetrics.CampaignID(c.ID)).Order(ent.Asc(admetrics.FieldDate)).AllX(ctx)
	if len(rows) != 2 || rows[0].Impressions != 2100 || rows[1].Impressions != 60 {
		t.Errorf("rows after the failed read: %+v", rows)
	}
}

// The final spend is written into the campaign as it is now, not as it was when the run read it.
func TestFinalSpendKeepsNewerNotes(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "finalspend")
	c := metaCampaign(t, db, tid)
	c = db.Campaign.UpdateOne(c).SetEndDate(time.Now().Add(-48 * time.Hour)).SetMetadata(map[string]any{"launch": "x"}).SaveX(ctx)
	db.AdMetrics.Create().SetTenantID(tid).SetCampaignID(c.ID).SetPlatform("meta").SetExternalCampaignID("mc7").
		SetDate(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)).SetSpend(12.5).SetLeads(3).SetCurrency("USD").ExecX(ctx)

	// Written by the optimiser after c was read.
	if err := mergeCampaignMeta(ctx, db, c.ID, map[string]any{optimiserMetaKey: map[string]any{"paused": []any{"ad1"}}}); err != nil {
		t.Fatal(err)
	}
	NewAdInsights(db, time.Hour, nil, zap.NewNop()).recordFinalSpend(ctx, c)

	got := db.Campaign.GetX(ctx, c.ID).Metadata
	if got["final_spend"] != 12.5 || got["final_results"] != 3.0 || got["launch"] != "x" {
		t.Errorf("final figures: %v", got)
	}
	if _, ok := got[optimiserMetaKey].(map[string]any); !ok {
		t.Errorf("the optimiser's note was lost: %v", got)
	}
}
