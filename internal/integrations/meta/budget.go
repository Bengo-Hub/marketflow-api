package meta

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// A running campaign's budget, spending limit and end date (owner 2026-12-01, plan section O).
// Fields follow the Marketing API reference (read 2026-12-01):
//   - Campaign daily_budget and lifetime_budget hold an Advantage campaign budget (budget on the
//     campaign); otherwise each ad set holds its own. Amounts are in the account currency's
//     smallest unit. spend_cap is the campaign's spending limit, at least USD 100 or the local
//     equivalent (ad account min_campaign_group_spend_cap); 922337203685478 removes it
//     (developers.facebook.com/docs/marketing-api/reference/ad-campaign-group/).
//   - Ad set end_time is ISO-8601 on update; a lifetime budget needs one; a lowered budget must
//     stay at least 10% above what was spent; a budget may change at most 4 times an hour
//     (developers.facebook.com/docs/marketing-api/reference/ad-campaign/,
//     developers.facebook.com/docs/marketing-api/overview/rate-limiting).

// NoSpendCap is the spend_cap value that removes a campaign's spending limit.
const NoSpendCap = "922337203685478"

// AdSetBudget is one ad set's budget and schedule.
type AdSetBudget struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	DailyBudget    string `json:"daily_budget"`
	LifetimeBudget string `json:"lifetime_budget"`
	StartTime      string `json:"start_time"`
	EndTime        string `json:"end_time"`
}

// CampaignBudget is a campaign's budget, spending limit and schedule with its ad sets.
type CampaignBudget struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	DailyBudget     string `json:"daily_budget"`
	LifetimeBudget  string `json:"lifetime_budget"`
	SpendCap        string `json:"spend_cap"`
	BudgetRemaining string `json:"budget_remaining"`
	StartTime       string `json:"start_time"`
	StopTime        string `json:"stop_time"`
	AdSets          struct {
		Data []AdSetBudget `json:"data"`
	} `json:"adsets"`
}

// ReadCampaignBudget reads a campaign's budget fields and up to 25 of its ad sets.
func (c *Client) ReadCampaignBudget(ctx context.Context, token, campaignID string) (*CampaignBudget, error) {
	var out CampaignBudget
	if err := c.fieldsOf(ctx, token, campaignID, "id,status,daily_budget,lifetime_budget,spend_cap,budget_remaining,start_time,stop_time,"+
		"adsets.limit(25){id,name,status,daily_budget,lifetime_budget,start_time,end_time}", &out); err != nil {
		return nil, fmt.Errorf("meta campaign budget: %w", err)
	}
	return &out, nil
}

// LifetimeSpend is what a campaign spent over its whole life (insights date_preset=maximum) and
// the account currency.
func (c *Client) LifetimeSpend(ctx context.Context, token, campaignID string) (float64, string, error) {
	q := url.Values{"access_token": {token}, "fields": {"spend,account_currency"}, "date_preset": {"maximum"}}
	var out struct {
		Data []Insights `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(campaignID)+"/insights?"+q.Encode(), &out); err != nil {
		return 0, "", fmt.Errorf("meta lifetime spend: %w", err)
	}
	var spend float64
	cur := ""
	for _, r := range out.Data {
		spend += Num(r.Spend)
		if r.Currency != "" {
			cur = r.Currency
		}
	}
	return spend, cur, nil
}

// AccountLimits are an ad account's currency and lowest campaign spending limit (smallest unit).
type AccountLimits struct {
	Currency          string `json:"currency"`
	MinCampaignCap    string `json:"min_campaign_group_spend_cap"`
	TimezoneOffsetUTC float64
}

// ReadAccountLimits reads an ad account's currency and lowest campaign spending limit.
func (c *Client) ReadAccountLimits(ctx context.Context, token, actID string) (*AccountLimits, error) {
	var out struct {
		Currency       string  `json:"currency"`
		MinCampaignCap string  `json:"min_campaign_group_spend_cap"`
		Offset         float64 `json:"timezone_offset_hours_utc"`
	}
	if err := c.fieldsOf(ctx, token, actPrefix(actID), "currency,min_campaign_group_spend_cap,timezone_offset_hours_utc", &out); err != nil {
		return nil, fmt.Errorf("meta account limits: %w", err)
	}
	return &AccountLimits{Currency: out.Currency, MinCampaignCap: out.MinCampaignCap, TimezoneOffsetUTC: out.Offset}, nil
}

// BudgetUpdate is the budget fields one POST /{id} changes; empty fields are left as they are.
// Amounts are in the account currency's smallest unit, as Meta takes them.
type BudgetUpdate struct {
	DailyBudget    int64
	LifetimeBudget int64
	// SpendCap is a campaign's spending limit in the smallest unit; NoSpendCap removes it.
	SpendCap string
	// EndTime is an ad set's ISO-8601 end; StopTime a campaign's.
	EndTime  string
	StopTime string
}

// Form is the update's form fields (without the token).
func (u BudgetUpdate) Form() url.Values {
	f := url.Values{}
	if u.DailyBudget > 0 {
		f.Set("daily_budget", strconv.FormatInt(u.DailyBudget, 10))
	}
	if u.LifetimeBudget > 0 {
		f.Set("lifetime_budget", strconv.FormatInt(u.LifetimeBudget, 10))
	}
	if strings.TrimSpace(u.SpendCap) != "" {
		f.Set("spend_cap", strings.TrimSpace(u.SpendCap))
	}
	if u.EndTime != "" {
		f.Set("end_time", u.EndTime)
	}
	if u.StopTime != "" {
		f.Set("stop_time", u.StopTime)
	}
	return f
}

// UpdateBudget changes a campaign's or an ad set's budget fields (POST /{id}).
func (c *Client) UpdateBudget(ctx context.Context, token, objectID string, u BudgetUpdate) error {
	form := u.Form()
	if len(form) == 0 {
		return nil
	}
	form.Set("access_token", token)
	var out struct {
		Success bool `json:"success"`
	}
	if err := c.postJSON(ctx, "/"+url.PathEscape(objectID), form, &out); err != nil {
		return fmt.Errorf("meta budget update: %w", err)
	}
	return nil
}

// minorUnits are currencies Meta counts without a smaller unit (offset 1); every other currency
// has an offset of 100 (developers.facebook.com/docs/marketing-api/currencies).
var minorUnits = map[string]bool{"CLP": true, "COP": true, "CRC": true, "HUF": true, "ISK": true, "IDR": true, "JPY": true,
	"KRW": true, "PYG": true, "TWD": true, "UGX": true, "VND": true}

// Offset is how many smallest units make one unit of the currency in Meta's budget fields.
func Offset(currency string) float64 {
	if minorUnits[strings.ToUpper(strings.TrimSpace(currency))] {
		return 1
	}
	return 100
}
