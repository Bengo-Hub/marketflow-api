package meta

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// The budget calls send the Marketing API's shapes: budgets and spend_cap in the smallest unit,
// 922337203685478 to remove a spend_cap, end_time on the ad set, and only the fields asked for.
func TestBudgetShapes(t *testing.T) {
	var forms []url.Values
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/v27.0/c1":
				if r.URL.Query().Get("fields") == "" {
					t.Error("campaign read without fields")
				}
				_, _ = w.Write([]byte(`{"id":"c1","status":"ACTIVE","spend_cap":"20000","start_time":"2026-11-20T10:00:00+0300",
					"adsets":{"data":[{"id":"as1","status":"ACTIVE","lifetime_budget":"500000","end_time":"2026-12-10T23:59:59+0300"}]}}`))
			case "/v27.0/c1/insights":
				if r.URL.Query().Get("date_preset") != "maximum" {
					t.Errorf("lifetime spend preset %q", r.URL.Query().Get("date_preset"))
				}
				_, _ = w.Write([]byte(`{"data":[{"spend":"1234.50","account_currency":"KES"}]}`))
			case "/v27.0/act_9":
				_, _ = w.Write([]byte(`{"currency":"KES","min_campaign_group_spend_cap":"1300000","timezone_offset_hours_utc":3}`))
			default:
				t.Errorf("unexpected read %s", r.URL.Path)
			}
			return
		}
		b, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(b))
		forms = append(forms, f)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()

	cb, err := c.ReadCampaignBudget(ctx, "t", "c1")
	if err != nil || cb.SpendCap != "20000" || len(cb.AdSets.Data) != 1 || cb.AdSets.Data[0].LifetimeBudget != "500000" {
		t.Fatalf("read: %+v %v", cb, err)
	}
	spend, cur, err := c.LifetimeSpend(ctx, "t", "c1")
	if err != nil || spend != 1234.5 || cur != "KES" {
		t.Fatalf("spend: %v %q %v", spend, cur, err)
	}
	lim, err := c.ReadAccountLimits(ctx, "t", "9")
	if err != nil || lim.MinCampaignCap != "1300000" || lim.TimezoneOffsetUTC != 3 {
		t.Fatalf("limits: %+v %v", lim, err)
	}

	for _, u := range []BudgetUpdate{{LifetimeBudget: 450000}, {SpendCap: NoSpendCap}, {EndTime: "2026-12-05T23:59:59+0300"}, {DailyBudget: 70000}} {
		if err := c.UpdateBudget(ctx, "t", "as1", u); err != nil {
			t.Fatal(err)
		}
	}
	want := []map[string]string{{"lifetime_budget": "450000"}, {"spend_cap": "922337203685478"}, {"end_time": "2026-12-05T23:59:59+0300"}, {"daily_budget": "70000"}}
	for i, w := range want {
		f := forms[i]
		if len(f) != len(w)+1 || f.Get("access_token") != "t" {
			t.Fatalf("update %d sent %v", i, f)
		}
		for k, v := range w {
			if f.Get(k) != v {
				t.Errorf("update %d %s = %q, want %q", i, k, f.Get(k), v)
			}
		}
	}
	if paths[len(paths)-1] != "POST /v27.0/as1" {
		t.Fatalf("update path %v", paths)
	}
	// Nothing to change sends nothing.
	n := len(forms)
	if err := c.UpdateBudget(ctx, "t", "as1", BudgetUpdate{}); err != nil || len(forms) != n {
		t.Fatal("an empty update was sent")
	}
	if Offset("KES") != 100 || Offset("ugx") != 1 || Offset("JPY") != 1 {
		t.Fatal("currency offsets")
	}
}
