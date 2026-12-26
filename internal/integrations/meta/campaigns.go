package meta

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AccountCampaign is one campaign of an ad account with its results over a date range.
type AccountCampaign struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Status          string `json:"status"`           // ACTIVE | PAUSED | DELETED | ARCHIVED
	EffectiveStatus string `json:"effective_status"` // ACTIVE | PAUSED | IN_PROCESS | WITH_ISSUES | ...
	Objective       string `json:"objective"`
	DailyBudget     string `json:"daily_budget"` // minor units
	LifetimeBudget  string `json:"lifetime_budget"`
	StartTime       string `json:"start_time"`
	StopTime        string `json:"stop_time"`
	Insights        struct {
		Data []Insights `json:"data"`
	} `json:"insights"`
}

// ListCampaigns reads an ad account's campaigns (up to 100, newest first) with their results
// between from and to (one Graph call; insights ride along as a field expansion).
func (c *Client) ListCampaigns(ctx context.Context, token, adAccountID string, from, to time.Time) ([]AccountCampaign, error) {
	if token == "" || adAccountID == "" {
		return nil, fmt.Errorf("meta: access token and ad account required")
	}
	rng := fmt.Sprintf(`{"since":"%s","until":"%s"}`, from.Format(time.DateOnly), to.Format(time.DateOnly))
	q := url.Values{
		"access_token": {token},
		"limit":        {"100"},
		"fields": {"id,name,status,effective_status,objective,daily_budget,lifetime_budget,start_time,stop_time," +
			"insights.time_range(" + rng + "){impressions,clicks,spend,ctr,actions,account_currency}"},
	}
	var out struct {
		Data []AccountCampaign `json:"data"`
	}
	path := "/act_" + url.PathEscape(strings.TrimPrefix(adAccountID, "act_")) + "/campaigns?" + q.Encode()
	if err := c.getJSON(ctx, path, &out); err != nil {
		return nil, fmt.Errorf("meta campaigns: %w", err)
	}
	return out.Data, nil
}

// CampaignDays reads one campaign's results per day between from and to.
func (c *Client) CampaignDays(ctx context.Context, token, campaignID string, from, to time.Time) ([]Insights, error) {
	q := url.Values{
		"access_token":   {token},
		"fields":         {"campaign_id,date_start,impressions,clicks,spend,ctr,actions,account_currency"},
		"time_range":     {fmt.Sprintf(`{"since":"%s","until":"%s"}`, from.Format(time.DateOnly), to.Format(time.DateOnly))},
		"time_increment": {"1"},
		"limit":          {"100"},
	}
	var out struct {
		Data []Insights `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(campaignID)+"/insights?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta campaign days: %w", err)
	}
	return out.Data, nil
}

// CampaignFrequency reads one campaign's average views per person over a window, as one total:
// reach is not a sum of days, so it is asked for without time_increment. 0 when Meta has no row.
func (c *Client) CampaignFrequency(ctx context.Context, token, campaignID string, from, to time.Time) (float64, error) {
	q := url.Values{
		"access_token": {token},
		"fields":       {"reach,frequency"},
		"time_range":   {fmt.Sprintf(`{"since":"%s","until":"%s"}`, from.Format(time.DateOnly), to.Format(time.DateOnly))},
	}
	var out struct {
		Data []struct {
			Frequency string `json:"frequency"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(campaignID)+"/insights?"+q.Encode(), &out); err != nil {
		return 0, fmt.Errorf("meta campaign frequency: %w", err)
	}
	if len(out.Data) == 0 {
		return 0, nil
	}
	return Num(out.Data[0].Frequency), nil
}

// Num reads one of Graph's numeric strings ("12", "3.45"); "" is 0.
func Num(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}
