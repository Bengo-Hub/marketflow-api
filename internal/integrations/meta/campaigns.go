package meta

import (
	"context"
	"encoding/json"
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

// ListCampaigns reads an ad account's campaigns with their results between from and to (insights
// ride along as a field expansion): every page, 100 a page, at most maxCampaignPages.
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
	var all []AccountCampaign
	after := ""
	for page := 0; page < maxCampaignPages; page++ {
		rows, next, err := c.campaignPage(ctx, adAccountID, q, after)
		if err != nil {
			if len(all) > 0 {
				return all, nil // the newest campaigns still show; the next read tries again
			}
			return nil, fmt.Errorf("meta campaigns: %w", err)
		}
		all = append(all, rows...)
		if next == "" {
			break
		}
		after = next
	}
	return all, nil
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

// CampaignAd is one ad of a campaign: whether it runs, and what Meta holds against it.
type CampaignAd struct {
	ID string `json:"id"`
	AdReview
	Issues []struct {
		Summary string `json:"error_summary"`
		Message string `json:"error_message"`
	} `json:"issues_info"`
}

// Why is Meta's reasons for not running the ad.
func (a CampaignAd) Why() []string {
	out := a.Reasons()
	for _, i := range a.Issues {
		out = append(out, firstOr(i.Summary, i.Message))
	}
	return out
}

// CampaignAds reads the ads in a campaign with their own state. The campaign's effective_status does
// not tell whether there is an ad in it. One page of 100 says enough.
func (c *Client) CampaignAds(ctx context.Context, token, campaignID string) ([]CampaignAd, error) {
	q := url.Values{
		"access_token": {token},
		"fields":       {"id,effective_status,issues_info,ad_review_feedback"},
		"limit":        {"100"},
	}
	var out struct {
		Data []CampaignAd `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(campaignID)+"/ads?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta campaign ads: %w", err)
	}
	return out.Data, nil
}

// AdSetAds is how many running ads one running ad set of a campaign has. Mixed is true when an
// ad there already mixes several creatives (a dynamic creative ad set, or an ad whose creative
// carries an asset feed: Meta's flexible format), so a single ad still gives Meta a choice.
type AdSetAds struct {
	AdSetID string
	Ads     int
	Mixed   bool
}

// CampaignAdsPerSet reads a campaign's running ads (effective_status ACTIVE, so their ad set and
// campaign run too) and counts them per ad set. One page of 200 is enough: a campaign with more
// running ads than that has no ad set short of creatives worth a warning.
func (c *Client) CampaignAdsPerSet(ctx context.Context, token, campaignID string) ([]AdSetAds, error) {
	q := url.Values{
		"access_token":     {token},
		"fields":           {"adset_id,adset{is_dynamic_creative},creative{asset_feed_spec}"},
		"effective_status": {`["ACTIVE"]`},
		"limit":            {"200"},
	}
	var out struct {
		Data []struct {
			AdSetID string `json:"adset_id"`
			AdSet   struct {
				IsDynamicCreative bool `json:"is_dynamic_creative"`
			} `json:"adset"`
			Creative struct {
				AssetFeedSpec json.RawMessage `json:"asset_feed_spec"`
			} `json:"creative"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(campaignID)+"/ads?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta campaign ads: %w", err)
	}
	var sets []AdSetAds
	at := map[string]int{}
	for _, ad := range out.Data {
		if ad.AdSetID == "" {
			continue
		}
		i, ok := at[ad.AdSetID]
		if !ok {
			i = len(sets)
			at[ad.AdSetID] = i
			sets = append(sets, AdSetAds{AdSetID: ad.AdSetID})
		}
		sets[i].Ads++
		feed := strings.TrimSpace(string(ad.Creative.AssetFeedSpec))
		if ad.AdSet.IsDynamicCreative || (feed != "" && feed != "null" && feed != "{}") {
			sets[i].Mixed = true
		}
	}
	return sets, nil
}

// Num reads one of Graph's numeric strings ("12", "3.45"); "" is 0.
func Num(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}
