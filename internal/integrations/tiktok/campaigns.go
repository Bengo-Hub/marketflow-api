package tiktok

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AdCampaign is one campaign of an advertiser account.
type AdCampaign struct {
	ID              string  `json:"campaign_id"`
	Name            string  `json:"campaign_name"`
	OperationStatus string  `json:"operation_status"` // ENABLE | DISABLE | DELETE
	SecondaryStatus string  `json:"secondary_status"` // CAMPAIGN_STATUS_ENABLE, ..._NOT_DELIVER ...
	Objective       string  `json:"objective_type"`
	BudgetMode      string  `json:"budget_mode"`
	Budget          float64 `json:"budget"`
	CreateTime      string  `json:"create_time"`
}

// ReportRow is a campaign's results (for one day when the report is daily). TikTok sends the
// metrics as strings.
type ReportRow struct {
	CampaignID  string
	Day         string
	Spend       float64
	Impressions int64
	Clicks      int64
	Conversions int64
}

func (c *Client) get(ctx context.Context, path string, q url.Values, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Access-Token", token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("tiktok %s: %w", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var env tiktokResponse
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("tiktok %s: unreadable reply (%d)", path, resp.StatusCode)
	}
	if env.Code != 0 {
		return fmt.Errorf("tiktok API error %d: %s", env.Code, env.Message)
	}
	return json.Unmarshal(env.Data, out)
}

// ListCampaigns reads an advertiser's campaigns (first 100).
func (c *Client) ListCampaigns(ctx context.Context, advertiserID, token string) ([]AdCampaign, error) {
	var data struct {
		List []AdCampaign `json:"list"`
	}
	q := url.Values{"advertiser_id": {advertiserID}, "page_size": {"100"}}
	if err := c.get(ctx, "/campaign/get/", q, token, &data); err != nil {
		return nil, err
	}
	return data.List, nil
}

// CampaignStatus is one campaign's operation status now; DELETE when TikTok no longer lists it.
func (c *Client) CampaignStatus(ctx context.Context, advertiserID, token, campaignID string) (string, error) {
	var data struct {
		List []AdCampaign `json:"list"`
	}
	f, _ := json.Marshal(map[string]any{"campaign_ids": []string{campaignID}})
	q := url.Values{"advertiser_id": {advertiserID}, "filtering": {string(f)}}
	if err := c.get(ctx, "/campaign/get/", q, token, &data); err != nil {
		return "", err
	}
	for _, cp := range data.List {
		if cp.ID == campaignID {
			if strings.Contains(cp.SecondaryStatus, "DELETE") {
				return "DELETE", nil
			}
			return cp.OperationStatus, nil
		}
	}
	return "DELETE", nil
}

// CampaignReport reads results per campaign between from and to; byDay splits them per day, and
// campaignID (optional) keeps one campaign.
func (c *Client) CampaignReport(ctx context.Context, advertiserID, token string, from, to time.Time, byDay bool, campaignID string) ([]ReportRow, error) {
	dims := []string{"campaign_id"}
	if byDay {
		dims = append(dims, "stat_time_day")
	}
	dj, _ := json.Marshal(dims)
	q := url.Values{
		"advertiser_id": {advertiserID}, "report_type": {"BASIC"}, "data_level": {"AUCTION_CAMPAIGN"},
		"dimensions": {string(dj)}, "metrics": {`["spend","impressions","clicks","conversion"]`},
		"start_date": {from.Format(time.DateOnly)}, "end_date": {to.Format(time.DateOnly)}, "page_size": {"1000"},
	}
	if campaignID != "" {
		ids, _ := json.Marshal([]string{campaignID})
		f, _ := json.Marshal([]map[string]string{{"field_name": "campaign_ids", "filter_type": "IN", "filter_value": string(ids)}})
		q.Set("filters", string(f))
	}
	var data struct {
		List []struct {
			Dimensions map[string]string `json:"dimensions"`
			Metrics    map[string]string `json:"metrics"`
		} `json:"list"`
	}
	if err := c.get(ctx, "/report/integrated/get/", q, token, &data); err != nil {
		return nil, err
	}
	out := make([]ReportRow, 0, len(data.List))
	for _, r := range data.List {
		f := func(k string) float64 { v, _ := strconv.ParseFloat(r.Metrics[k], 64); return v }
		day := r.Dimensions["stat_time_day"]
		if len(day) >= 10 {
			day = day[:10]
		}
		out = append(out, ReportRow{CampaignID: r.Dimensions["campaign_id"], Day: day, Spend: f("spend"),
			Impressions: int64(f("impressions")), Clicks: int64(f("clicks")), Conversions: int64(f("conversion"))})
	}
	return out, nil
}
