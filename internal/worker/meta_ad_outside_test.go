package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/bengobox/marketflow-api/internal/platform/adfigures"
)

// The campaigns a business made in Meta's Ads Manager are stored beside our own over every page, a
// second read replaces their days, our own campaign is not stored twice, and the pages that were
// read count even when a later one fails.
func TestMetaCampaignsMadeOutside(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "meta-outside")
	metaCampaign(t, db, tid) // ours, mc7
	t.Cleanup(func() { _, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx) })
	now := time.Now().UTC()
	d1, d2 := now.AddDate(0, 0, -2).Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly)
	spend, state, failPage, failStates := "510.50", "ACTIVE", false, false
	day := func(id, name, date, spend, actions string) string {
		return `{"campaign_id":"` + id + `","campaign_name":"` + name + `","date_start":"` + date + `","impressions":"2000","clicks":"40","ctr":"2.0","spend":"` +
			spend + `","account_currency":"KES","actions":[` + actions + `]}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "/act_91/campaigns"):
			if failStates {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"limit","code":17}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"mc7","effective_status":"ACTIVE"},{"id":"mc8","effective_status":"` + state + `"}]}`))
		case strings.HasSuffix(r.URL.Path, "/act_91/insights") && q.Get("level") == "campaign" && q.Get("time_increment") == "1":
			if q.Get("after") == "" {
				_, _ = w.Write([]byte(`{"data":[` + day("mc7", "Ours", d2, "100", "") + `,` + day("mc8", "Soap sale", d2, spend, `{"action_type":"lead","value":"3"}`) +
					`],"paging":{"next":"more","cursors":{"after":"p2"}}}`))
				return
			}
			if failPage {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"limit","code":17}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[` + day("mc8", "Soap sale", d1, "489.50", `{"action_type":"lead","value":"2"}`) + `]}`))
		default:
			t.Errorf("asked for %s", r.URL)
		}
	}))
	defer srv.Close()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType(adaccounts.TypeOf[adaccounts.Meta]).
		SetExternalID("act_91").SetDisplayName("Ads").SetStatus("active").SaveX(ctx)
	a := NewAdInsights(db, time.Hour, nil, zap.NewNop())
	a.meta = meta.NewClient("").WithBaseURL(srv.URL)

	if err := a.storeOutside(ctx, acc, "tok", now); err != nil {
		t.Fatal(err)
	}
	spend, state = "520.50", "PAUSED"
	if err := a.storeOutside(ctx, acc, "tok", now); err != nil {
		t.Fatal(err)
	}
	rows := db.AdMetrics.Query().Where(admetrics.TenantID(tid)).Order(ent.Desc(admetrics.FieldDate)).AllX(ctx)
	if len(rows) != 2 {
		t.Fatalf("%d rows, want the two days of the outside campaign: %+v", len(rows), rows)
	}
	if r := rows[0]; r.ExternalCampaignID != "mc8" || r.CampaignID != uuid.Nil || r.Spend != 520.5 || r.Clicks != 40 || r.Leads != 3 ||
		r.Currency != "KES" || r.Cpl != 173.5 || r.Date.Format(time.DateOnly) != d2 {
		t.Fatalf("newest day %+v", r)
	}
	list, err := adfigures.Outside(ctx, db, tid, now.AddDate(0, 0, -30), now)
	if err != nil || len(list) != 1 {
		t.Fatalf("outside %+v %v", list, err)
	}
	if c := list[0]; c.Platform != "meta" || c.Name != "Soap sale" || c.Status != "paused" || c.Spend != 1010 || c.Results != 5 || c.CostPerResult != 202 {
		t.Fatalf("outside campaign %+v", c)
	}

	// A failed second page or a failed read of the states is not silent, and keeps what was read.
	spend, failPage, failStates = "530.50", true, true
	if err := a.storeOutside(ctx, acc, "tok", now); err == nil {
		t.Fatal("a failed page was not reported")
	}
	if r := db.AdMetrics.Query().Where(admetrics.TenantID(tid)).Order(ent.Desc(admetrics.FieldDate)).FirstX(ctx); r.Spend != 530.5 {
		t.Fatalf("the page that was read is lost: %+v", r)
	}
}
