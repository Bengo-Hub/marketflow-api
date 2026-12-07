package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Opportunity score and recommendations (Marketing API "Opportunity Score and Recommendations",
// read 2026-12-07, examples on v27.0):
//   - GET /act_{id}/recommendations lists the account's recommendations, each with its signature,
//     the ad objects it is about, an Ads Manager link and Meta's estimate;
//   - the opportunity score (0 to 100) comes only on the business level request
//     GET /{business_id}/recommendations, one item per ad account, omitted when Meta has none;
//   - POST /act_{id}/recommendations with recommendation_signature applies the types Meta lists
//     as applicable through the API (ApplyableRecommendation). Meta offers no undo of an apply.

// Recommendation is one of Meta's recommendations for an ad account.
type Recommendation struct {
	Signature string   `json:"recommendation_signature"`
	Type      string   `json:"type"`
	Name      string   `json:"recommendation_name"`
	Stage     string   `json:"recommendation_stage"`
	Time      string   `json:"recommendation_time"`
	ObjectIDs []string `json:"object_ids"`
	URL       string   `json:"url"`
	Level     string   `json:"level"`
	Content   struct {
		Body                string          `json:"body"`
		LiftEstimate        string          `json:"lift_estimate"`
		OpportunityScoreLft json.RawMessage `json:"opportunity_score_lift"`
	} `json:"recommendation_content"`
}

// Kind is the recommendation's type in upper case, from type or, on business requests, its name.
func (r Recommendation) Kind() string {
	if r.Type != "" {
		return strings.ToUpper(r.Type)
	}
	return strings.ToUpper(r.Name)
}

// applyable are the types Meta documents as applicable with POST /act_{id}/recommendations.
var applyable = map[string]bool{
	"ADVANTAGE_PLUS_AUDIENCE": true, "APLUSC_STANDARD_ENHANCEMENTS_BUNDLE": true, "AUTOFLOW_OPT_IN": true,
	"AUTOMATIC_PLACEMENTS": true, "BACKGROUND_GENERATION": true, "CONVERSION_LEADS_OPTIMIZATION": true,
	"CREATIVE_FATIGUE": true, "LANDING_PAGE_VIEW_OPTIMIZATION_GOAL": true, "MUSIC": true,
	"PERFORMANT_CREATIVE_REELS_OPT_IN": true, "PRODUCT_SET_BOOSTING": true, "SCALE_GOOD_CAMPAIGN": true,
	"SHOPS_ADS_SAOFF": true, "UNCROP_IMAGE": true,
}

// spends are the types whose apply raises a budget or adds ad sets that spend.
var spends = map[string]bool{"SCALE_GOOD_CAMPAIGN": true, "BUDGET_LIMITED": true, "CONVERSION_LEADS_OPTIMIZATION": true}

// ApplyableRecommendation reports whether Meta lets the API apply this type, and SpendingRecommendation
// whether applying it changes what the account spends.
func ApplyableRecommendation(kind string) bool { return applyable[strings.ToUpper(kind)] }
func SpendingRecommendation(kind string) bool  { return spends[strings.ToUpper(kind)] }

// Recommendations reads the ad account's recommendations.
func (c *Client) Recommendations(ctx context.Context, token, actID string) ([]Recommendation, error) {
	q := url.Values{"access_token": {token}}
	var out struct {
		Data []struct {
			Recommendations []Recommendation `json:"recommendations"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"/recommendations?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta recommendations: %w", err)
	}
	var list []Recommendation
	for _, d := range out.Data {
		list = append(list, d.Recommendations...)
	}
	return list, nil
}

// OpportunityScore reads the ad account's opportunity score through its business portfolio. ok is
// false when Meta has no score for it.
func (c *Client) OpportunityScore(ctx context.Context, token, businessID, actID string) (score float64, ok bool, err error) {
	if businessID == "" {
		return 0, false, nil
	}
	q := url.Values{"access_token": {token}, "fields": {"ad_account_id,opportunity_score"}}
	var out struct {
		Data []struct {
			AdAccountID string   `json:"ad_account_id"`
			Score       *float64 `json:"opportunity_score"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(businessID)+"/recommendations?"+q.Encode(), &out); err != nil {
		return 0, false, fmt.Errorf("meta opportunity score: %w", err)
	}
	want := strings.TrimPrefix(actID, "act_")
	for _, d := range out.Data {
		if strings.TrimPrefix(d.AdAccountID, "act_") == want && d.Score != nil {
			return *d.Score, true, nil
		}
	}
	return 0, false, nil
}

// ApplyRecommendation applies one recommendation by its signature. Meta refuses a stale one and
// leaves the ads unchanged.
func (c *Client) ApplyRecommendation(ctx context.Context, token, actID, signature string) error {
	if signature == "" {
		return fmt.Errorf("meta apply recommendation: a signature is required")
	}
	var out struct {
		Success bool `json:"success"`
	}
	form := url.Values{"access_token": {token}, "recommendation_signature": {signature}}
	if err := c.postJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"/recommendations", form, &out); err != nil {
		return fmt.Errorf("meta apply recommendation: %w", err)
	}
	if !out.Success {
		return fmt.Errorf("meta apply recommendation: Meta did not confirm it")
	}
	return nil
}

// AdRanking is an ad's ranking against ads competing for the same audience (insights, level ad).
// Each is ABOVE_AVERAGE, AVERAGE, BELOW_AVERAGE_35, BELOW_AVERAGE_20, BELOW_AVERAGE_10 or UNKNOWN.
type AdRanking struct {
	AdID         string `json:"ad_id"`
	AdName       string `json:"ad_name"`
	CampaignID   string `json:"campaign_id"`
	CampaignName string `json:"campaign_name"`
	Quality      string `json:"quality_ranking"`
	Engagement   string `json:"engagement_rate_ranking"`
	Conversion   string `json:"conversion_rate_ranking"`
}

// AdRankings reads the last 7 days' rankings of the account's ads that had results.
func (c *Client) AdRankings(ctx context.Context, token, actID string) ([]AdRanking, error) {
	q := url.Values{"access_token": {token}, "level": {"ad"}, "date_preset": {"last_7d"}, "limit": {"100"},
		"fields": {"ad_id,ad_name,campaign_id,campaign_name,quality_ranking,engagement_rate_ranking,conversion_rate_ranking"}}
	var out struct {
		Data []AdRanking `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"/insights?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta ad rankings: %w", err)
	}
	return out.Data, nil
}

// WithBaseURL points the client at another Graph address (tests in other packages); "" keeps it.
func (c *Client) WithBaseURL(u string) *Client {
	if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
		c.baseURL = u
	}
	return c
}

// BelowAverage reports whether a ranking is below average.
func BelowAverage(r string) bool { return strings.HasPrefix(strings.ToUpper(r), "BELOW_AVERAGE") }
