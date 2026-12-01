package tiktok

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// A running campaign's budget (owner 2026-12-01, plan section O). Shapes follow TikTok API for
// Business v1.3 (rendered in a browser and read 2026-12-01):
//   - /campaign/update/ takes advertiser_id, campaign_id and budget; budget_mode cannot change and
//     a new budget must be at least 105% of what was spent
//     (business-api.tiktok.com/portal/docs/update-a-campaign/v1.3).
//   - /adgroup/budget/update/ takes up to 20 {adgroup_id, budget} (at once) or
//     {adgroup_id, scheduled_budget} (from about midnight in the account's time zone, not used);
//     nothing can change from 23:55 to 00:00
//     (business-api.tiktok.com/portal/docs/update-the-budgets-of-ad-groups/v1.3).
//   - /adgroup/update/ replaces the whole ad group, so MarketFlow never uses it for the end date;
//     an earlier end is held by MarketFlow (it pauses the campaign) and a later one is a step in
//     Ads Manager (business-api.tiktok.com/portal/docs/update-an-ad-group/v1.3).

// AdGroupBudget is one ad group's budget and schedule.
type AdGroupBudget struct {
	ID              string  `json:"adgroup_id"`
	Name            string  `json:"adgroup_name"`
	OperationStatus string  `json:"operation_status"`
	BudgetMode      string  `json:"budget_mode"`
	Budget          float64 `json:"budget"`
	ScheduleType    string  `json:"schedule_type"`
	ScheduleStart   string  `json:"schedule_start_time"`
	ScheduleEnd     string  `json:"schedule_end_time"`
}

// AdGroupBudgets reads a campaign's ad groups with their budgets and schedules (first 50).
func (c *Client) AdGroupBudgets(ctx context.Context, token, advertiserID, campaignID string) ([]AdGroupBudget, error) {
	f, _ := json.Marshal(map[string]any{"campaign_ids": []string{campaignID}})
	var out struct {
		List []AdGroupBudget `json:"list"`
	}
	err := c.call(ctx, http.MethodGet, "/adgroup/get/", token, url.Values{"advertiser_id": {advertiserID}, "filtering": {string(f)}, "page_size": {"50"},
		"fields": {`["adgroup_id","adgroup_name","operation_status","budget_mode","budget","schedule_type","schedule_start_time","schedule_end_time"]`}}, nil, &out)
	return out.List, err
}

// Campaign reads one campaign (its budget mode and budget).
func (c *Client) Campaign(ctx context.Context, token, advertiserID, campaignID string) (AdCampaign, error) {
	f, _ := json.Marshal(map[string]any{"campaign_ids": []string{campaignID}})
	var out struct {
		List []AdCampaign `json:"list"`
	}
	if err := c.call(ctx, http.MethodGet, "/campaign/get/", token, url.Values{"advertiser_id": {advertiserID}, "filtering": {string(f)}}, nil, &out); err != nil {
		return AdCampaign{}, err
	}
	if len(out.List) == 0 {
		return AdCampaign{}, fmt.Errorf("tiktok campaign %s not found", campaignID)
	}
	return out.List[0], nil
}

// UpdateCampaignBudget changes a campaign's budget (its mode stays).
func (c *Client) UpdateCampaignBudget(ctx context.Context, token, advertiserID, campaignID string, budget float64) error {
	return c.call(ctx, http.MethodPost, "/campaign/update/", token, nil,
		map[string]any{"advertiser_id": advertiserID, "campaign_id": campaignID, "budget": round2(budget)}, nil)
}

// UpdateAdGroupBudget changes one ad group's budget at once (the budget list; its mode stays).
// scheduled_budget, which waits for the next midnight, is not used: the owner sees the change and
// MarketFlow reads it back straight away.
func (c *Client) UpdateAdGroupBudget(ctx context.Context, token, advertiserID, adGroupID string, budget float64) error {
	body := map[string]any{"advertiser_id": advertiserID,
		"budget": []map[string]any{{"adgroup_id": adGroupID, "budget": round2(budget)}}}
	return c.call(ctx, http.MethodPost, "/adgroup/budget/update/", token, nil, body, nil)
}

func round2(v float64) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'f', 2, 64), 64)
	return f
}
