package meta

import (
	"context"
	"fmt"
	"net/url"
	"time"
)

// maxDayPages bounds the pages of one account's days: 500 rows a page.
const maxDayPages = 20

// CampaignDay is one day of one campaign as the account-wide read returns it.
type CampaignDay struct {
	Insights
	Name string `json:"campaign_name"`
}

// AccountDays reads the results per day of every campaign on the ad account between from and to,
// with one request a page instead of one per campaign. Meta returns only days on which something
// was shown. https://developers.facebook.com/documentation/ads-commerce/marketing-api/reference/ad-account/insights
func (c *Client) AccountDays(ctx context.Context, token, adAccountID string, from, to time.Time) ([]CampaignDay, error) {
	if token == "" || adAccountID == "" {
		return nil, fmt.Errorf("meta: access token and ad account required")
	}
	q := url.Values{
		"access_token":   {token},
		"level":          {"campaign"},
		"fields":         {"campaign_id,campaign_name,date_start,impressions,clicks,spend,ctr,actions,account_currency"},
		"time_range":     {fmt.Sprintf(`{"since":"%s","until":"%s"}`, from.Format(time.DateOnly), to.Format(time.DateOnly))},
		"time_increment": {"1"},
		"limit":          {"500"},
	}
	var all []CampaignDay
	for page := 0; page < maxDayPages; page++ {
		var out struct {
			Data   []CampaignDay `json:"data"`
			Paging struct {
				Next    string `json:"next"`
				Cursors struct {
					After string `json:"after"`
				} `json:"cursors"`
			} `json:"paging"`
		}
		if err := c.getJSON(ctx, "/"+actPrefix(url.PathEscape(adAccountID))+"/insights?"+q.Encode(), &out); err != nil {
			return all, fmt.Errorf("meta account days: %w", err)
		}
		all = append(all, out.Data...)
		if out.Paging.Next == "" || out.Paging.Cursors.After == "" {
			break
		}
		q.Set("after", out.Paging.Cursors.After)
	}
	return all, nil
}

// CampaignStates reads the state of every campaign on the ad account (ACTIVE, PAUSED, WITH_ISSUES
// and so on) by campaign id.
func (c *Client) CampaignStates(ctx context.Context, token, adAccountID string) (map[string]string, error) {
	q := url.Values{"access_token": {token}, "fields": {"id,effective_status"}, "limit": {"200"}}
	states, after := map[string]string{}, ""
	for page := 0; page < maxCampaignPages; page++ {
		rows, next, err := c.campaignPage(ctx, adAccountID, q, after)
		if err != nil {
			return states, fmt.Errorf("meta campaign states: %w", err)
		}
		for _, r := range rows {
			states[r.ID] = r.EffectiveStatus
		}
		if next == "" {
			break
		}
		after = next
	}
	return states, nil
}
