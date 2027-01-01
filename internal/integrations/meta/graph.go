// Package meta is a thin Meta Graph API client for campaign CRUD + insights.
// Scope is deliberately minimal — MarketFlow stores its own Campaign rows
// and mirrors status/budget to Meta via this client; insights are fetched
// daily into AdMetrics. No gRPC, no SDK, just HTTP + JSON.
package meta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// GraphVersion is the one Graph API version MarketFlow calls. v27.0 since 2026-11-10 (Marketing
// API v27.0 changes checked against MarketFlow's calls: none affect it), the newest one on
// 2026-12-28. Meta has announced that the next one drops method override (method=), field aliases
// (.as()) and JSONP callbacks; MarketFlow uses none of them. The worker's GraphVersionWatch emails
// the platform owner when Meta releases it; upgrades stay a reviewed change. GraphURL and DialogURL are its bases; every Meta call site uses them.
const (
	GraphVersion = "v27.0"
	GraphURL     = "https://graph.facebook.com/" + GraphVersion
	DialogURL    = "https://www.facebook.com/" + GraphVersion + "/dialog/oauth"
)

const defaultGraphVersion = GraphVersion

// Client talks to graph.facebook.com with a tenant-specific page or ad
// account access token. Platform credentials (app_id / app_secret) are NOT
// needed here — they live in the OAuth exchange path.
type Client struct {
	httpClient *http.Client
	version    string
	baseURL    string
	// edits keeps Meta's pause between two changes of one campaign (edit_gap.go).
	edits editClock
}

// NewClient builds a client with sane timeouts. version="" defaults to GraphVersion.
func NewClient(version string) *Client {
	if version == "" {
		version = defaultGraphVersion
	}
	return &Client{
		httpClient: &http.Client{Timeout: 20 * time.Second},
		version:    version,
		baseURL:    "https://graph.facebook.com",
	}
}

// WithSecret makes every call carry appsecret_proof (see proof.go).
func (c *Client) WithSecret(secret SecretSource) *Client {
	c.httpClient.Transport = NewProofTransport(c.httpClient.Transport, secret)
	return c
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		inEnglish(req.URL)
	}
	resp, err := c.httpClient.Do(req)
	if req.Method != http.MethodGet {
		c.edits.answered(path.Base(req.URL.Path))
	}
	return resp, WithoutAddress(err)
}

// answerLocale is the language Meta's reasons are asked in.
const answerLocale = "en_US"

// inEnglish asks for the answer to a change in English. Meta writes its reasons in the language of the
// request ("locale", Graph API, Handle errors, read 2027-01-01), and without one in that of the person
// who connected the account: on 2026-12-30 a refusal came in Swahili, while several refusals are known
// only by their words (adsmanager remedyFor). On a lead form the same parameter is the language of the
// form itself, so it is left alone there.
func inEnglish(u *url.URL) {
	if path.Base(u.Path) == "leadgen_forms" || strings.Contains(u.RawQuery, "locale=") {
		return
	}
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += "locale=" + answerLocale
}

// WithoutAddress is the reason a Graph request failed. Go puts the whole address in a failed
// request's error, and a Graph address carries the access token, while errors reach the logs, the
// database and the owner. Every Graph call made with a plain http.Client passes its error through
// here.
func WithoutAddress(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("Meta did not answer: %w", ue.Err)
	}
	return err
}

// CampaignInput is the minimal shape of a Meta campaign. Objective, special
// ad categories and targeting live on AdSet; we expose only what marketflow
// currently surfaces in the Campaign schema.
type CampaignInput struct {
	Name                string   `json:"name"`
	Objective           string   `json:"objective,omitempty"`       // OUTCOME_LEADS, OUTCOME_SALES, etc.
	Status              string   `json:"status,omitempty"`          // ACTIVE | PAUSED
	DailyBudget         int64    `json:"daily_budget,omitempty"`    // cents
	LifetimeBudget      int64    `json:"lifetime_budget,omitempty"` // cents
	SpecialAdCategories []string `json:"special_ad_categories,omitempty"`
}

// CampaignResponse is the envelope returned by POST /act_{id}/campaigns and
// GET /{campaign_id}.
type CampaignResponse struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	Objective      string `json:"objective"`
	DailyBudget    string `json:"daily_budget"`
	LifetimeBudget string `json:"lifetime_budget"`
	CreatedTime    string `json:"created_time"`
	UpdatedTime    string `json:"updated_time"`
}

// CreateCampaign POSTs to /act_{adAccountID}/campaigns. adAccountID must
// NOT include the `act_` prefix — the helper adds it.
func (c *Client) CreateCampaign(ctx context.Context, accessToken, adAccountID string, in CampaignInput) (*CampaignResponse, error) {
	if accessToken == "" || adAccountID == "" {
		return nil, fmt.Errorf("meta: access token + ad account id required")
	}
	form := url.Values{}
	form.Set("access_token", accessToken)
	form.Set("name", in.Name)
	if in.Objective != "" {
		form.Set("objective", in.Objective)
	}
	if in.Status != "" {
		form.Set("status", in.Status)
	}
	if in.DailyBudget > 0 {
		form.Set("daily_budget", fmt.Sprintf("%d", in.DailyBudget))
	}
	if in.LifetimeBudget > 0 {
		form.Set("lifetime_budget", fmt.Sprintf("%d", in.LifetimeBudget))
	}
	if in.DailyBudget <= 0 && in.LifetimeBudget <= 0 {
		// Meta refuses a campaign whose budget sits on its ad sets unless this is stated (error
		// 100, subcode 4834011, seen 2026-12-06). False: each ad set keeps its own budget, so a
		// boost never spends another ad set's money.
		form.Set("is_adset_budget_sharing_enabled", "false")
	}
	if len(in.SpecialAdCategories) > 0 {
		cats, _ := json.Marshal(in.SpecialAdCategories)
		form.Set("special_ad_categories", string(cats))
	} else {
		form.Set("special_ad_categories", "[]")
	}
	endpoint := fmt.Sprintf("%s/%s/act_%s/campaigns", c.baseURL, c.version, url.PathEscape(strings.TrimPrefix(adAccountID, "act_")))
	resp, err := c.postForm(ctx, endpoint, form)
	if err != nil {
		return nil, err
	}
	if _, err := madeID(resp); err != nil {
		return nil, fmt.Errorf("meta campaign: %w", err)
	}
	return decodeCampaign(resp)
}

// UpdateCampaign PATCHes /{campaign_id} — Meta accepts POST with the same
// fields as an update, which we use for simplicity.
func (c *Client) UpdateCampaign(ctx context.Context, accessToken, campaignID string, in CampaignInput) (*CampaignResponse, error) {
	if accessToken == "" || campaignID == "" {
		return nil, fmt.Errorf("meta: access token + campaign id required")
	}
	form := url.Values{}
	form.Set("access_token", accessToken)
	if in.Name != "" {
		form.Set("name", in.Name)
	}
	if in.Status != "" {
		form.Set("status", in.Status)
	}
	if in.DailyBudget > 0 {
		form.Set("daily_budget", fmt.Sprintf("%d", in.DailyBudget))
	}
	if in.LifetimeBudget > 0 {
		form.Set("lifetime_budget", fmt.Sprintf("%d", in.LifetimeBudget))
	}
	endpoint := fmt.Sprintf("%s/%s/%s", c.baseURL, c.version, url.PathEscape(campaignID))
	resp, err := c.postForm(ctx, endpoint, form)
	if err != nil {
		return nil, err
	}
	if err := refusedQuietly(resp); err != nil {
		return nil, err
	}
	return decodeCampaign(resp)
}

// DeleteCampaign sends DELETE /{campaign_id} once. No error is not yet proof: RemoveCampaign
// checks what Meta says about the campaign afterwards.
func (c *Client) DeleteCampaign(ctx context.Context, accessToken, campaignID string) error {
	_, err := c.deleteOnce(ctx, accessToken, campaignID)
	return err
}

// deleteOnce is DeleteCampaign with a short record of Meta's answer (answerOf).
func (c *Client) deleteOnce(ctx context.Context, accessToken, campaignID string) (string, error) {
	if accessToken == "" || campaignID == "" {
		return "", fmt.Errorf("meta: access token + campaign id required")
	}
	endpoint := fmt.Sprintf("%s/%s/%s?access_token=%s", c.baseURL, c.version, url.PathEscape(campaignID), url.QueryEscape(accessToken))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	answer := answerOf(resp.StatusCode, b, resp.Header.Get("X-Fb-Trace-Id"))
	if err := answerErr(resp.StatusCode, b); err != nil {
		return answer, err
	}
	return answer, refusedQuietly(b)
}

// Insights is the aggregate metrics row for a campaign over a date range. Leads and messaging
// conversations come from the actions list (insights has no "leads" field); the cost per result
// is computed by the caller from spend.
type Insights struct {
	CampaignID  string          `json:"campaign_id"`
	AdID        string          `json:"ad_id,omitempty"`
	Date        string          `json:"date_start"`
	Impressions string          `json:"impressions"`
	Clicks      string          `json:"clicks"`
	Spend       string          `json:"spend"`
	CTR         string          `json:"ctr"`
	Currency    string          `json:"account_currency"`
	Actions     []insightAction `json:"actions"`
	// ThruPlays are video plays to the end or 15 s (video_thruplay_watched_actions); asked only
	// by the per-ad lifetime read.
	ThruPlays []insightAction `json:"video_thruplay_watched_actions,omitempty"`
}

// insightAction is one entry of an insights actions list.
type insightAction struct {
	ActionType string `json:"action_type"`
	Value      string `json:"value"`
}

// actionCount sums the values of one action type in a list.
func actionCount(list []insightAction, actionType string) int64 {
	var total int64
	for _, a := range list {
		if actionType == "" || a.ActionType == actionType {
			var n int64
			_, _ = fmt.Sscan(a.Value, &n)
			total += n
		}
	}
	return total
}

// ThreeSecondViews are the ad's 3 second video views (the "video_view" action).
func (i Insights) ThreeSecondViews() int64 { return actionCount(i.Actions, "video_view") }

// ThruPlayCount are the ad's ThruPlays (any action type in that list).
func (i Insights) ThruPlayCount() int64 { return actionCount(i.ThruPlays, "") }

// leadActions are the action types that count as a lead; conversationActions as a WhatsApp or
// Messenger conversation started. Meta's docs do not list them on the pages checked, so every
// known name is accepted (docs/integrations/meta-paid-ads-apis.md).
var (
	leadActions         = map[string]bool{"lead": true, "onsite_conversion.lead_grouped": true, "leadgen_grouped": true, "offsite_conversion.fb_pixel_lead": true}
	conversationActions = map[string]bool{"onsite_conversion.messaging_conversation_started_7d": true}
)

// Results counts leads and conversations in the actions list. Lead types can overlap (lead and
// lead_grouped), so the largest lead count is used, not the sum.
func (i Insights) Results() (leads, conversations int64) {
	for _, a := range i.Actions {
		var n int64
		_, _ = fmt.Sscan(a.Value, &n)
		switch {
		case leadActions[a.ActionType] && n > leads:
			leads = n
		case conversationActions[a.ActionType]:
			conversations += n
		}
	}
	return leads, conversations
}

// GetCampaignInsights fetches today's metrics for a single campaign. Today is the ad account's own
// day (Date), which can be ahead of UTC. With nothing shown yet the row is empty, without a Date.
func (c *Client) GetCampaignInsights(ctx context.Context, accessToken, campaignID string) (*Insights, error) {
	if accessToken == "" || campaignID == "" {
		return nil, fmt.Errorf("meta: access token + campaign id required")
	}
	q := url.Values{}
	q.Set("access_token", accessToken)
	q.Set("fields", "campaign_id,date_start,impressions,clicks,spend,ctr,actions,account_currency")
	q.Set("date_preset", "today")
	q.Set("time_increment", "1")
	endpoint := fmt.Sprintf("%s/%s/%s/insights?%s", c.baseURL, c.version, url.PathEscape(campaignID), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if err := answerErr(resp.StatusCode, b); err != nil {
		return nil, fmt.Errorf("meta insights: %w", err)
	}
	var env struct {
		Data []Insights `json:"data"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, err
	}
	if len(env.Data) == 0 {
		return &Insights{CampaignID: campaignID}, nil
	}
	return &env.Data[0], nil
}

func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if err := answerErr(resp.StatusCode, b); err != nil {
		return nil, err
	}
	return b, nil
}

func decodeCampaign(b []byte) (*CampaignResponse, error) {
	var cr CampaignResponse
	if err := json.Unmarshal(b, &cr); err != nil {
		return nil, fmt.Errorf("meta decode: %w", err)
	}
	return &cr, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// GetAdLifetimeInsights returns each ad's lifetime totals in an ad set (level=ad), for the budget
// optimiser.
func (c *Client) GetAdLifetimeInsights(ctx context.Context, accessToken, adSetID string) ([]Insights, error) {
	if accessToken == "" || adSetID == "" {
		return nil, fmt.Errorf("meta: access token + ad set id required")
	}
	// The creative learning loop also reads views, clicks and ThruPlays. If Meta refuses the wider
	// field list, the optimiser's own fields are read once more on their own, so the loser pause
	// never depends on the extra metrics.
	rows, err := c.adLifetimeInsights(ctx, accessToken, adSetID, adLifetimeFieldsFull)
	if err != nil {
		var narrow error
		if rows, narrow = c.adLifetimeInsights(ctx, accessToken, adSetID, adLifetimeFieldsBasic); narrow != nil {
			return nil, errors.Join(err, narrow)
		}
	}
	return rows, nil
}

// The per-ad lifetime fields: the full list for the learning loop, the basic one the optimiser needs.
const (
	adLifetimeFieldsFull  = "ad_id,impressions,clicks,ctr,spend,actions,account_currency,video_thruplay_watched_actions"
	adLifetimeFieldsBasic = "ad_id,spend,actions,account_currency"
)

func (c *Client) adLifetimeInsights(ctx context.Context, accessToken, adSetID, fields string) ([]Insights, error) {
	q := url.Values{}
	q.Set("access_token", accessToken)
	q.Set("level", "ad")
	q.Set("fields", fields)
	q.Set("date_preset", "maximum")
	endpoint := fmt.Sprintf("%s/%s/%s/insights?%s", c.baseURL, c.version, url.PathEscape(adSetID), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := answerErr(resp.StatusCode, b); err != nil {
		return nil, fmt.Errorf("meta ad insights: %w", err)
	}
	var env struct {
		Data []Insights `json:"data"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, err
	}
	return env.Data, nil
}
