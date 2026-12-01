package google

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The budget calls send v26's shapes: amount_micros for a DAILY budget, total_amount_micros for a
// CUSTOM_PERIOD one (rounded to the cent), end_date_time as "yyyy-MM-dd 23:59:59", and a clear
// of end_date_time with the mask and no value.
func TestBudgetShapes(t *testing.T) {
	var bodies []map[string]any
	var paths, queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		paths = append(paths, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/googleAds:search") {
			q, _ := m["query"].(string)
			queries = append(queries, q)
			if strings.Contains(q, "metrics.cost_micros") {
				_, _ = w.Write([]byte(`{"results":[{"campaign":{"id":"111"},"metrics":{"costMicros":"12340000"}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"results":[{"campaign":{"id":"111","status":"ENABLED","advertisingChannelType":"PERFORMANCE_MAX",
				"startDateTime":"2026-11-25 00:00:00","endDateTime":"2026-12-24 23:59:59"},
				"campaignBudget":{"resourceName":"customers/42/campaignBudgets/9","period":"CUSTOM_PERIOD","totalAmountMicros":"300000000","explicitlyShared":false}}]}`))
			return
		}
		bodies = append(bodies, m)
		_, _ = w.Write([]byte(`{"results":[{"resourceName":"x"}]}`))
	}))
	defer srv.Close()
	ads := AdsFromSettings(srv.Client(), map[string]string{"api_version": "v26"}, "tok")
	ads.Base = srv.URL
	ctx := context.Background()

	info, err := ads.CampaignBudget(ctx, "42", "111")
	if err != nil || info.Period != "CUSTOM_PERIOD" || info.Total != 300 || info.End != "2026-12-24 23:59:59" || info.BudgetResource != "customers/42/campaignBudgets/9" {
		t.Fatalf("read: %+v %v", info, err)
	}
	if !strings.Contains(queries[0], "campaign.end_date_time") || !strings.Contains(queries[0], "campaign.id = 111") {
		t.Fatalf("query: %s", queries[0])
	}
	if _, err := ads.CampaignBudget(ctx, "42", "1 OR 1=1"); err == nil {
		t.Fatal("a campaign id that is not digits must be refused")
	}
	spend, err := ads.CampaignSpend(ctx, "42", "111", time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	if err != nil || spend != 12.34 || !strings.Contains(queries[1], "BETWEEN '2026-11-25' AND '2026-12-02'") {
		t.Fatalf("spend: %v %v %s", spend, err, queries[1])
	}

	if err := ads.SetBudgetAmount(ctx, "42", "customers/42/campaignBudgets/9", "CUSTOM_PERIOD", 250.004); err != nil {
		t.Fatal(err)
	}
	if err := ads.SetBudgetAmount(ctx, "42", "customers/42/campaignBudgets/9", "DAILY", 12.5); err != nil {
		t.Fatal(err)
	}
	if err := ads.SetCampaignEnd(ctx, "42", "111", "2026-12-20"); err != nil {
		t.Fatal(err)
	}
	if err := ads.SetCampaignEnd(ctx, "42", "111", ""); err != nil {
		t.Fatal(err)
	}
	op := func(i int) map[string]any {
		ops, _ := bodies[i]["operations"].([]any)
		o, _ := ops[0].(map[string]any)
		return o
	}
	upd := func(i int) map[string]any { u, _ := op(i)["update"].(map[string]any); return u }
	if op(0)["updateMask"] != "total_amount_micros" || upd(0)["totalAmountMicros"] != "250000000" || upd(0)["amountMicros"] != nil {
		t.Fatalf("total: %v", bodies[0])
	}
	if op(1)["updateMask"] != "amount_micros" || upd(1)["amountMicros"] != "12500000" {
		t.Fatalf("daily: %v", bodies[1])
	}
	if op(2)["updateMask"] != "end_date_time" || upd(2)["endDateTime"] != "2026-12-20 23:59:59" || upd(2)["resourceName"] != "customers/42/campaigns/111" {
		t.Fatalf("end: %v", bodies[2])
	}
	if _, has := upd(3)["endDateTime"]; has || op(3)["updateMask"] != "end_date_time" {
		t.Fatalf("clear: %v", bodies[3])
	}
	if !strings.HasSuffix(paths[len(paths)-1], "/customers/42/campaigns:mutate") || !strings.HasSuffix(paths[len(paths)-3], "/customers/42/campaignBudgets:mutate") {
		t.Fatalf("paths: %v", paths)
	}
	if err := ads.SetBudgetAmount(ctx, "42", "customers/42/campaigns/111", "DAILY", 5); err == nil {
		t.Fatal("a resource that is not a budget must be refused")
	}
}
