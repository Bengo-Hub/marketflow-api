package google

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"
)

// A running campaign's budget and end date (owner 2026-12-01, plan section O). Request shapes
// follow the Google Ads API v26 reference (read 2026-12-01):
//   - CampaignBudget: amount_micros is the average daily budget when period is DAILY;
//     total_amount_micros is the lifetime total when period is CUSTOM_PERIOD; period is immutable
//     and a campaign cannot move to a budget of another period (CANNOT_CHANGE_BUDGET_PERIOD), so a
//     daily campaign never becomes a total budget one
//     (developers.google.com/google-ads/api/reference/rpc/v26/CampaignBudget).
//   - Campaign.end_date_time is "yyyy-MM-dd HH:mm:ss" in the account's time zone; clearing it
//     makes the campaign run indefinitely; it can never be set in the past (CANNOT_SET_DATE_TO_PAST)
//     (developers.google.com/google-ads/api/reference/rpc/v26/Campaign).

// BudgetInfo is one campaign's budget and dates as Google reads them.
type BudgetInfo struct {
	CampaignID string `json:"campaign_id"`
	Status     string `json:"status"`
	Channel    string `json:"channel"`
	// BudgetResource is the campaign budget's resource name.
	BudgetResource string `json:"budget_resource"`
	// Period is DAILY or CUSTOM_PERIOD (a total budget).
	Period string `json:"period"`
	// Daily and Total are in the account currency (micros / 1,000,000).
	Daily float64 `json:"daily"`
	Total float64 `json:"total"`
	// Shared is a budget several campaigns use; MarketFlow does not change it from one campaign.
	Shared bool `json:"shared"`
	// Start and End are Google's "yyyy-MM-dd HH:mm:ss" in the account's time zone ("" for none).
	Start string `json:"start"`
	End   string `json:"end"`
}

var digitsRe = regexp.MustCompile(`^\d+$`)

// CampaignBudget reads one campaign's budget and dates.
func (a Ads) CampaignBudget(ctx context.Context, customerID, campaignID string) (BudgetInfo, error) {
	if !digitsRe.MatchString(campaignID) {
		return BudgetInfo{}, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign.status, campaign.advertising_channel_type, "+
		"campaign.start_date_time, campaign.end_date_time, campaign_budget.resource_name, campaign_budget.period, "+
		"campaign_budget.amount_micros, campaign_budget.total_amount_micros, campaign_budget.explicitly_shared "+
		"FROM campaign WHERE campaign.id = "+campaignID+" LIMIT 1")
	if err != nil {
		return BudgetInfo{}, err
	}
	if len(rows) == 0 {
		return BudgetInfo{}, fmt.Errorf("google ads: campaign %s not found", campaignID)
	}
	c, b := obj(rows[0], "campaign"), obj(rows[0], "campaignBudget")
	info := BudgetInfo{CampaignID: campaignID, Status: text(c, "status"), Channel: text(c, "advertisingChannelType"),
		Start: text(c, "startDateTime"), End: text(c, "endDateTime"),
		BudgetResource: text(b, "resourceName"), Period: text(b, "period"),
		Daily: float64(int64Of(b["amountMicros"])) / 1e6, Total: float64(int64Of(b["totalAmountMicros"])) / 1e6}
	info.Shared, _ = b["explicitlyShared"].(bool)
	if info.Period == "" {
		info.Period = "DAILY"
	}
	return info, nil
}

// CampaignSpend is what one campaign cost from one day to another (the account's time zone).
func (a Ads) CampaignSpend(ctx context.Context, customerID, campaignID string, from, to time.Time) (float64, error) {
	if !digitsRe.MatchString(campaignID) {
		return 0, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, metrics.cost_micros FROM campaign WHERE campaign.id = "+campaignID+
		" AND segments.date BETWEEN '"+from.Format(time.DateOnly)+"' AND '"+to.Format(time.DateOnly)+"'")
	if err != nil {
		return 0, err
	}
	var micros int64
	for _, r := range rows {
		micros += int64Of(obj(r, "metrics")["costMicros"])
	}
	return float64(micros) / 1e6, nil
}

// Micros turns an amount into micros, rounded to the cent: Google refuses an amount that is not a
// multiple of the currency's smallest unit (NON_MULTIPLE_OF_MINIMUM_CURRENCY_UNIT).
func Micros(amount float64) int64 { return int64(math.Round(amount*100)) * 10_000 }

var budgetResource = regexp.MustCompile(`^customers/\d+/campaignBudgets/\d+$`)

// SetBudgetAmount changes a budget's amount: the daily amount for a DAILY budget, the total for a
// CUSTOM_PERIOD one.
func (a Ads) SetBudgetAmount(ctx context.Context, customerID, budgetRN, period string, amount float64) error {
	if !budgetResource.MatchString(budgetRN) {
		return fmt.Errorf("google ads: %q is not a campaign budget", budgetRN)
	}
	if amount <= 0 {
		return fmt.Errorf("google ads: a budget must be above zero")
	}
	field, mask := "amountMicros", "amount_micros"
	if period == "CUSTOM_PERIOD" {
		field, mask = "totalAmountMicros", "total_amount_micros"
	}
	_, err := a.mutate(ctx, customerID, "campaignBudgets", []map[string]any{{
		"updateMask": mask,
		"update":     map[string]any{"resourceName": budgetRN, field: strconv.FormatInt(Micros(amount), 10)},
	}})
	return err
}

// SetCampaignEnd sets a campaign's last day (end of that day in the account's time zone); an
// empty day clears the end date, so the campaign runs until it is paused.
func (a Ads) SetCampaignEnd(ctx context.Context, customerID, campaignID, day string) error {
	if !digitsRe.MatchString(campaignID) {
		return fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	update := map[string]any{"resourceName": "customers/" + CustomerDigits(customerID) + "/campaigns/" + campaignID}
	if day != "" {
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			return fmt.Errorf("google ads: %q is not a day", day)
		}
		update["endDateTime"] = day + " 23:59:59"
	}
	_, err := a.mutate(ctx, customerID, "campaigns", []map[string]any{{"updateMask": "end_date_time", "update": update}})
	return err
}
