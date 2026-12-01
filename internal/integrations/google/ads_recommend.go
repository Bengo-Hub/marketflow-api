package google

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// Recommendations automation (plan section N, owner 2026-12-01). Read 2026-12-01:
//   - RecommendationType v26: developers.google.com/google-ads/api/reference/rpc/v26/RecommendationTypeEnum.RecommendationType
//   - ApplyRecommendationOperation and its apply_parameters (call_asset needs
//     ad_asset_apply_parameters with new_assets or existing_assets and a scope; campaign_budget takes
//     new_budget_amount_micros): developers.google.com/google-ads/api/reference/rpc/v26/ApplyRecommendationOperation
//   - impact.base_metrics and impact.potential_metrics (impressions, clicks, cost_micros,
//     conversions, all_conversions, video_views), Customer.optimization_score,
//     Customer.optimization_score_weight and Campaign.optimization_score:
//     developers.google.com/google-ads/api/docs/recommendations
//   - ResponsiveSearchAdAssetRecommendation: current_ad and recommended_assets (new headlines and
//     descriptions only), so applying it changes the existing ad and Undo writes the old texts back.

// RecMetrics are Google's estimate of an account's numbers before or after a recommendation.
type RecMetrics struct {
	Impressions    float64 `json:"impressions,omitempty"`
	Clicks         float64 `json:"clicks,omitempty"`
	CostMicros     int64   `json:"cost_micros,omitempty"`
	Conversions    float64 `json:"conversions,omitempty"`
	AllConversions float64 `json:"all_conversions,omitempty"`
	VideoViews     float64 `json:"video_views,omitempty"`
}

// RecImpact is a recommendation's estimated impact (Google says the metrics available differ by
// recommendation and campaign type, so any of them may be zero).
type RecImpact struct {
	Base      RecMetrics `json:"base"`
	Potential RecMetrics `json:"potential"`
}

// Empty reports an impact without any number.
func (i *RecImpact) Empty() bool {
	return i == nil || (i.Base == RecMetrics{} && i.Potential == RecMetrics{})
}

// recDetails are the fields of the second, optional read: a field Google drops from a later
// version only loses the details, never the recommendations (the asset group read lost a whole
// panel to a removed field on 2026-12-01).
const recDetails = "SELECT recommendation.resource_name, recommendation.ad_group, recommendation.campaign_budget, recommendation.impact, " +
	"recommendation.campaign_budget_recommendation, recommendation.forecasting_campaign_budget_recommendation, " +
	"recommendation.marginal_roi_campaign_budget_recommendation, recommendation.responsive_search_ad_asset_recommendation, " +
	"recommendation.responsive_search_ad_improve_ad_strength_recommendation FROM recommendation WHERE recommendation.dismissed = FALSE LIMIT 100"

// RecommendationDetails adds impact, the ad group, the budget and the current ad to recs (read by
// Recommendations). An error leaves recs as they were.
func (a Ads) RecommendationDetails(ctx context.Context, customerID string, recs []Recommendation) error {
	rows, err := a.search(ctx, customerID, recDetails)
	if err != nil {
		return err
	}
	by := map[string]map[string]any{}
	for _, r := range rows {
		m := obj(r, "recommendation")
		if rn := text(m, "resourceName"); rn != "" {
			by[rn] = m
		}
	}
	for i := range recs {
		m := by[recs[i].ResourceName]
		if m == nil {
			continue
		}
		if g := text(m, "adGroup"); g != "" {
			recs[i].AdGroupID = g[strings.LastIndex(g, "/")+1:]
		}
		recs[i].BudgetResource = text(m, "campaignBudget")
		if imp := obj(m, "impact"); imp != nil {
			x := &RecImpact{Base: metricsOf(obj(imp, "baseMetrics")), Potential: metricsOf(obj(imp, "potentialMetrics"))}
			if !x.Empty() {
				recs[i].Impact = x
			}
		}
		for _, k := range []string{"campaignBudgetRecommendation", "forecastingCampaignBudgetRecommendation", "marginalRoiCampaignBudgetRecommendation"} {
			if b := obj(m, k); b != nil {
				recs[i].CurrentBudgetMicros = int64Of(b["currentBudgetAmountMicros"])
				recs[i].RecommendedBudgetMicros = int64Of(b["recommendedBudgetAmountMicros"])
			}
		}
		for _, k := range []string{"responsiveSearchAdAssetRecommendation", "responsiveSearchAdImproveAdStrengthRecommendation"} {
			if ad := obj(obj(m, k), "currentAd"); ad != nil {
				recs[i].AdID = idText(ad["id"])
				if recs[i].AdID == "" {
					if rn := text(ad, "resourceName"); rn != "" {
						recs[i].AdID = rn[strings.LastIndex(rn, "/")+1:]
					}
				}
			}
		}
	}
	return nil
}

func metricsOf(m map[string]any) RecMetrics {
	return RecMetrics{Impressions: floatOf(m["impressions"]), Clicks: floatOf(m["clicks"]), CostMicros: int64Of(m["costMicros"]),
		Conversions: floatOf(m["conversions"]), AllConversions: floatOf(m["allConversions"]), VideoViews: floatOf(m["videoViews"])}
}

// floatOf reads a double Google sends as a JSON number (or, for safety, a string).
func floatOf(v any) float64 {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0
		}
		return n
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0
		}
		return f
	}
	return 0
}

// ApplyRecommendationWith applies one recommendation with apply parameters: params is the one
// apply_parameters member, e.g. {"campaignBudget": {"newBudgetAmountMicros": "5000000"}} or
// {"callAsset": {"adAssetApplyParameters": {...}}}. nil applies it as Google proposed it.
func (a Ads) ApplyRecommendationWith(ctx context.Context, customerID, rn string, params map[string]any) error {
	cid := CustomerDigits(customerID)
	if !strings.HasPrefix(rn, "customers/"+cid+"/recommendations/") {
		return fmt.Errorf("google ads: %q is not a recommendation of this account", rn)
	}
	op := map[string]any{"resourceName": rn}
	for k, v := range params {
		op[k] = v
	}
	return a.do(ctx, http.MethodPost, "/customers/"+cid+"/recommendations:apply", map[string]any{"operations": []map[string]any{op}}, nil)
}

// CustomerAssetLinks lists the account-level asset links (an asset recommendation may add its
// assets to the account instead of the campaign).
func (a Ads) CustomerAssetLinks(ctx context.Context, customerID string) ([]string, error) {
	rows, err := a.search(ctx, customerID, "SELECT customer_asset.resource_name, customer_asset.status FROM customer_asset "+
		"WHERE customer_asset.status != 'REMOVED' LIMIT 500")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if rn := text(obj(r, "customerAsset"), "resourceName"); rn != "" {
			out = append(out, rn)
		}
	}
	return out, nil
}

// RemoveCustomerAssets takes account-level asset links out.
func (a Ads) RemoveCustomerAssets(ctx context.Context, customerID string, links []string) error {
	return a.removeAll(ctx, customerID, "customerAssets", links)
}

// AdTexts is a responsive search ad's headlines and descriptions as Google holds them (text and
// pinned field), so Undo can write them back.
type AdTexts struct {
	Headlines    []map[string]any `json:"headlines"`
	Descriptions []map[string]any `json:"descriptions"`
}

// ResponsiveAdTexts reads one responsive search ad's texts.
func (a Ads) ResponsiveAdTexts(ctx context.Context, customerID, adID string) (AdTexts, error) {
	if !digitsOnly.MatchString(adID) {
		return AdTexts{}, fmt.Errorf("google ads: %q is not an ad id", adID)
	}
	rows, err := a.search(ctx, customerID, "SELECT ad_group_ad.ad.id, ad_group_ad.ad.responsive_search_ad.headlines, "+
		"ad_group_ad.ad.responsive_search_ad.descriptions FROM ad_group_ad WHERE ad_group_ad.ad.id = "+adID+" LIMIT 1")
	if err != nil {
		return AdTexts{}, err
	}
	if len(rows) == 0 {
		return AdTexts{}, fmt.Errorf("google ads: ad %s not found", adID)
	}
	rsa := obj(obj(obj(rows[0], "adGroupAd"), "ad"), "responsiveSearchAd")
	return AdTexts{Headlines: adTextList(rsa["headlines"]), Descriptions: adTextList(rsa["descriptions"])}, nil
}

func adTextList(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		m, ok := x.(map[string]any)
		if !ok || text(m, "text") == "" {
			continue
		}
		e := map[string]any{"text": text(m, "text")}
		if p := text(m, "pinnedField"); p != "" && p != "UNSPECIFIED" {
			e["pinnedField"] = p
		}
		out = append(out, e)
	}
	return out
}

// SetResponsiveAdTexts writes a responsive search ad's headlines and descriptions (Undo of an RSA
// recommendation; ads.mutate updates these fields in place).
func (a Ads) SetResponsiveAdTexts(ctx context.Context, customerID, adID string, t AdTexts) error {
	if !digitsOnly.MatchString(adID) || len(t.Headlines) == 0 || len(t.Descriptions) == 0 {
		return fmt.Errorf("google ads: nothing to write back on ad %q", adID)
	}
	_, err := a.mutate(ctx, customerID, "ads", []map[string]any{{"updateMask": "responsive_search_ad.headlines,responsive_search_ad.descriptions",
		"update": map[string]any{"resourceName": "customers/" + CustomerDigits(customerID) + "/ads/" + adID,
			"responsiveSearchAd": map[string]any{"headlines": t.Headlines, "descriptions": t.Descriptions}}}})
	return err
}

// AdGroupAds lists the ad group's live ads (ad_group_ad resource names).
func (a Ads) AdGroupAds(ctx context.Context, customerID, adGroupID string) ([]string, error) {
	if !digitsOnly.MatchString(adGroupID) {
		return nil, fmt.Errorf("google ads: %q is not an ad group id", adGroupID)
	}
	rows, err := a.search(ctx, customerID, "SELECT ad_group.id, ad_group_ad.resource_name, ad_group_ad.status FROM ad_group_ad "+
		"WHERE ad_group.id = "+adGroupID+" AND ad_group_ad.status != 'REMOVED' LIMIT 500")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if rn := text(obj(r, "adGroupAd"), "resourceName"); rn != "" {
			out = append(out, rn)
		}
	}
	return out, nil
}

// RemoveAdGroupAds removes ads (Undo of a new responsive search ad).
func (a Ads) RemoveAdGroupAds(ctx context.Context, customerID string, ads []string) error {
	return a.removeAll(ctx, customerID, "adGroupAds", ads)
}

// AdGroupRotation reads an ad group's ad rotation mode (OPTIMIZE, ROTATE_FOREVER).
func (a Ads) AdGroupRotation(ctx context.Context, customerID, adGroupID string) (string, error) {
	if !digitsOnly.MatchString(adGroupID) {
		return "", fmt.Errorf("google ads: %q is not an ad group id", adGroupID)
	}
	rows, err := a.search(ctx, customerID, "SELECT ad_group.id, ad_group.ad_rotation_mode FROM ad_group WHERE ad_group.id = "+adGroupID+" LIMIT 1")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("google ads: ad group %s not found", adGroupID)
	}
	return text(obj(rows[0], "adGroup"), "adRotationMode"), nil
}

// SetAdGroupRotation sets an ad group's ad rotation mode.
func (a Ads) SetAdGroupRotation(ctx context.Context, customerID, adGroupID, mode string) error {
	if !digitsOnly.MatchString(adGroupID) || (mode != "OPTIMIZE" && mode != "ROTATE_FOREVER") {
		return fmt.Errorf("google ads: no rotation %q for ad group %q", mode, adGroupID)
	}
	_, err := a.mutate(ctx, customerID, "adGroups", []map[string]any{{"updateMask": "ad_rotation_mode",
		"update": map[string]any{"resourceName": "customers/" + CustomerDigits(customerID) + "/adGroups/" + adGroupID, "adRotationMode": mode}}})
	return err
}

// CampaignScore is one running campaign's optimisation score (0 to 1).
type CampaignScore struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Score float64 `json:"score"`
}

// OptimisationScores reads the account's optimisation score (ok false when Google gives none, as
// for a manager or a new account) and each running campaign's.
func (a Ads) OptimisationScores(ctx context.Context, customerID string) (account float64, ok bool, camps []CampaignScore, err error) {
	rows, err := a.search(ctx, customerID, "SELECT customer.id, customer.optimization_score, customer.optimization_score_weight FROM customer LIMIT 1")
	if err != nil {
		return 0, false, nil, err
	}
	if len(rows) > 0 {
		c := obj(rows[0], "customer")
		if v, has := c["optimizationScore"]; has {
			account, ok = floatOf(v), true
		}
	}
	rows, err = a.search(ctx, customerID, "SELECT campaign.id, campaign.name, campaign.optimization_score FROM campaign "+
		"WHERE campaign.status = 'ENABLED' LIMIT 200")
	if err != nil {
		return account, ok, nil, err
	}
	for _, r := range rows {
		c := obj(r, "campaign")
		if v, has := c["optimizationScore"]; has {
			camps = append(camps, CampaignScore{ID: idText(c["id"]), Name: text(c, "name"), Score: floatOf(v)})
		}
	}
	return account, ok, camps, nil
}
