package tiktok

import (
	"context"
	"testing"
)

// The budget calls send TikTok v1.3's shapes: /campaign/update/ with the budget only (the mode
// cannot change) and /adgroup/budget/update/ with a budget list (never /adgroup/update/, which
// replaces the whole ad group).
func TestBudgetUpdateShapes(t *testing.T) {
	f := &fakeTikTok{body: `{"code":0,"message":"OK","data":{}}`}
	c := f.client(t)
	ctx := context.Background()
	if err := c.UpdateCampaignBudget(ctx, "tok", "adv1", "c1", 150.456); err != nil {
		t.Fatal(err)
	}
	if f.path != "/campaign/update/" || f.token != "tok" || len(f.payload) != 3 || f.payload["advertiser_id"] != "adv1" ||
		f.payload["campaign_id"] != "c1" || f.payload["budget"] != 150.46 {
		t.Fatalf("campaign budget: %s %v", f.path, f.payload)
	}
	if err := c.UpdateAdGroupBudget(ctx, "tok", "adv1", "g1", 300); err != nil {
		t.Fatal(err)
	}
	list, _ := f.payload["budget"].([]any)
	item, _ := list[0].(map[string]any)
	if f.path != "/adgroup/budget/update/" || len(f.payload) != 2 || len(list) != 1 || item["adgroup_id"] != "g1" || item["budget"] != 300.0 {
		t.Fatalf("ad group budget: %s %v", f.path, f.payload)
	}
	if _, ok := f.payload["scheduled_budget"]; ok {
		t.Fatal("scheduled_budget waits for midnight and must not be sent")
	}

	f.body = `{"code":0,"data":{"list":[{"adgroup_id":"g1","budget_mode":"BUDGET_MODE_TOTAL","budget":300,"schedule_type":"SCHEDULE_START_END","schedule_end_time":"2026-12-08 20:59:59","operation_status":"ENABLE"}]}}`
	groups, err := c.AdGroupBudgets(ctx, "tok", "adv1", "c1")
	if err != nil || len(groups) != 1 || groups[0].ScheduleEnd != "2026-12-08 20:59:59" || groups[0].BudgetMode != "BUDGET_MODE_TOTAL" {
		t.Fatalf("ad groups: %+v %v", groups, err)
	}
	if f.path != "/adgroup/get/" || f.query.Get("advertiser_id") != "adv1" || f.query.Get("filtering") != `{"campaign_ids":["c1"]}` {
		t.Fatalf("ad group read: %s %v", f.path, f.query)
	}

	f.body = `{"code":40002,"message":"Budget should be at least 105% of the spend"}`
	if err := c.UpdateCampaignBudget(ctx, "tok", "adv1", "c1", 1); err == nil {
		t.Fatal("a TikTok refusal must come back as an error")
	}
}
