package adsetup

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Google's recommendations (plan section N, owner 2026-12-01; research in the plan's "N research"):
//   - recommendations that only add or change ads and assets apply on their own on the daily run,
//     each with Undo (what was added is removed, a changed ad gets its old texts back, a rotation
//     its old mode); a business that chose approve-first (ads.auto_optimise.google_recommendations.mode
//     = approve) gets them as approval cards instead, with the same Undo after Approve;
//   - recommendations that change spend (budgets, bids, keywords, where ads run, and any type
//     MarketFlow does not know) are approval cards with Google's estimated impact, approvable on
//     the campaign page or by a WhatsApp reply (the Monday summary's codes); a budget raise never
//     goes above the business's Run ads cap (its total cap spread over its run days);
//   - recommendations the API cannot apply well (Demand Gen ad strength, text ads, the account's
//     dynamic images control, tag coverage, Merchant Center) are steps in Google Ads with the link.

// KeyRecMode is the business's choice for no-spend recommendations: auto (default) or approve.
const KeyRecMode = "ads.auto_optimise.google_recommendations.mode"

// Recommendation modes.
const (
	RecModeAuto    = "auto"
	RecModeApprove = "approve"
)

// RecMode is the business's mode (auto unless set to approve).
func RecMode(ctx context.Context, db *ent.Client, tid uuid.UUID) string {
	if strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, tid, KeyRecMode)), RecModeApprove) {
		return RecModeApprove
	}
	return RecModeAuto
}

// applyRecs only add or change ads and assets, and MarketFlow can undo each.
var applyRecs = map[string]bool{"SITELINK_ASSET": true, "CALLOUT_ASSET": true, "CALL_ASSET": true,
	"RESPONSIVE_SEARCH_AD_ASSET": true, "RESPONSIVE_SEARCH_AD_IMPROVE_AD_STRENGTH": true, "RESPONSIVE_SEARCH_AD": true,
	"OPTIMIZE_AD_ROTATION": true}

// guideRecs change no spend but are done in Google Ads (or Merchant Center), with why.
var guideRecs = map[string]string{
	"IMPROVE_DEMAND_GEN_AD_STRENGTH":                          "Google lists what each Demand Gen ad lacks in Google Ads; the API has no way to apply it.",
	"TEXT_AD":                                                 "Expanded text ads can no longer be created; add a responsive search ad instead.",
	"LEAD_FORM_ASSET":                                         "MarketFlow adds its own lead form with your privacy link (the lead-ready change); Google's version needs the form's wording from you.",
	"DYNAMIC_IMAGE_EXTENSION_OPT_IN":                          "The account's dynamic images control is set in Google Ads only; MarketFlow already turns image extraction on per campaign.",
	"IMPROVE_GOOGLE_TAG_COVERAGE":                             "The Google tag goes on more pages of your website.",
	"REFRESH_CUSTOMER_MATCH_LIST":                             "A customer list was not refreshed in 90 days. MarketFlow refreshes its own list every week once Customer Match is approved.",
	"SHOPPING_ADD_AGE_GROUP":                                  "Fixed in Merchant Center.",
	"SHOPPING_ADD_COLOR":                                      "Fixed in Merchant Center.",
	"SHOPPING_ADD_GENDER":                                     "Fixed in Merchant Center.",
	"SHOPPING_ADD_GTIN":                                       "Fixed in Merchant Center.",
	"SHOPPING_ADD_MORE_IDENTIFIERS":                           "Fixed in Merchant Center.",
	"SHOPPING_ADD_SIZE":                                       "Fixed in Merchant Center.",
	"SHOPPING_FIX_DISAPPROVED_PRODUCTS":                       "Fixed in Merchant Center.",
	"SHOPPING_FIX_MERCHANT_CENTER_ACCOUNT_SUSPENSION_WARNING": "Fixed in Merchant Center.",
	"SHOPPING_FIX_SUSPENDED_MERCHANT_CENTER_ACCOUNT":          "Fixed in Merchant Center.",
}

// budgetRecs change a campaign budget's daily amount (campaign_budget apply parameters).
var budgetRecs = map[string]bool{"CAMPAIGN_BUDGET": true, "FORECASTING_CAMPAIGN_BUDGET": true, "MARGINAL_ROI_CAMPAIGN_BUDGET": true}

// raiseRecs raise spend without an amount MarketFlow can bound (applied as Google proposes only
// when the business has no Run ads cap).
var raiseRecs = map[string]bool{"RAISE_BUDGET_PERFORMANCE_TOO_LOW": true}

// skippedRecs are left out: the optimiser does their job itself.
var skippedRecs = map[string]bool{"IMPROVE_PERFORMANCE_MAX_AD_STRENGTH": true}

// changesSpend reports a recommendation that changes what is spent: every type that is not an
// ad, asset or Google Ads step, a new one included (the safe side when Google adds a type).
func changesSpend(t string) bool {
	_, guide := guideRecs[t]
	return !applyRecs[t] && !guide
}

// recTitle is a recommendation's title in words.
func recTitle(t string) string {
	if s := recTitles[t]; s != "" {
		return s
	}
	return "Google suggests: " + strings.ToLower(words(t))
}

var recTitles = map[string]string{
	"SITELINK_ASSET": "Add Google's suggested sitelinks", "CALLOUT_ASSET": "Add Google's suggested callouts",
	"CALL_ASSET": "Add your phone number as a call asset", "RESPONSIVE_SEARCH_AD_ASSET": "Add Google's suggested headlines and descriptions to a search ad",
	"RESPONSIVE_SEARCH_AD_IMPROVE_AD_STRENGTH": "Improve a search ad's strength with Google's texts", "RESPONSIVE_SEARCH_AD": "Add Google's suggested search ad",
	"OPTIMIZE_AD_ROTATION": "Show the best performing ads more often (optimised rotation)",
	"CAMPAIGN_BUDGET":      "Raise a budget that limits the campaign", "FORECASTING_CAMPAIGN_BUDGET": "Raise a budget before a busy period",
	"MARGINAL_ROI_CAMPAIGN_BUDGET": "Change a budget for a better return", "RAISE_BUDGET_PERFORMANCE_TOO_LOW": "Raise a budget that is too low to perform",
	"MOVE_UNUSED_BUDGET": "Move unused budget to a campaign that needs it",
}

// Impact is Google's estimate on a recommendation card, in the account's currency.
type Impact struct {
	Base      google.RecMetrics `json:"base"`
	Potential google.RecMetrics `json:"potential"`
	Currency  string            `json:"currency,omitempty"`
	// CurrentBudget, RecommendedBudget and CapBudget are daily amounts (whole currency units, two
	// decimals) for a budget recommendation; CapBudget is the most MarketFlow will set.
	CurrentBudget     float64 `json:"current_budget,omitempty"`
	RecommendedBudget float64 `json:"recommended_budget,omitempty"`
	CapBudget         float64 `json:"cap_budget,omitempty"`
}

func units(micros int64) float64 { return math.Round(float64(micros)/1e4) / 100 }

// impactOf is the card's impact (nil without any number).
func impactOf(r google.Recommendation, currency string) *Impact {
	if r.Impact.Empty() && r.RecommendedBudgetMicros == 0 {
		return nil
	}
	x := &Impact{Currency: currency, CurrentBudget: units(r.CurrentBudgetMicros), RecommendedBudget: units(r.RecommendedBudgetMicros)}
	if r.Impact != nil {
		x.Base, x.Potential = r.Impact.Base, r.Impact.Potential
	}
	return x
}

// ImpactLines are the impact in words, for the card, the email and WhatsApp.
func ImpactLines(x *Impact) []string {
	if x == nil {
		return nil
	}
	var out []string
	if x.RecommendedBudget > 0 {
		s := fmt.Sprintf("Daily budget %s %.2f to %s %.2f", x.Currency, x.CurrentBudget, x.Currency, x.RecommendedBudget)
		if x.CapBudget > 0 && x.CapBudget < x.RecommendedBudget {
			s += fmt.Sprintf(" (MarketFlow sets at most %s %.2f, your Run ads cap)", x.Currency, x.CapBudget)
		}
		out = append(out, strings.TrimSpace(s))
	}
	var parts []string
	if d := x.Potential.Clicks - x.Base.Clicks; math.Abs(d) >= 1 {
		parts = append(parts, signed(d, 0)+" clicks")
	}
	if d := x.Potential.Conversions - x.Base.Conversions; math.Abs(d) >= 0.1 {
		parts = append(parts, signed(d, 1)+" conversions")
	}
	if d := x.Potential.Impressions - x.Base.Impressions; len(parts) == 0 && math.Abs(d) >= 1 {
		parts = append(parts, signed(d, 0)+" impressions")
	}
	if len(parts) > 0 {
		s := "Google estimates " + strings.Join(parts, " and ")
		if d := units(x.Potential.CostMicros - x.Base.CostMicros); math.Abs(d) >= 0.01 {
			s += fmt.Sprintf(", cost %s%s %.2f", map[bool]string{true: "+", false: "-"}[d > 0], x.Currency, math.Abs(d))
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func signed(v float64, decimals int) string {
	s := strconv.FormatFloat(math.Abs(v), 'f', decimals, 64)
	if v < 0 {
		return "-" + s
	}
	return "+" + s
}

// recommendations applies the no-spend recommendations (or lists them in approve mode), lists the
// rest for approval and the Google Ads steps; a listed one Google no longer proposes expires.
func (o *AutoOptimiser) recommendations(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant) error {
	recs, err := ads.Recommendations(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	if derr := ads.RecommendationDetails(ctx, a.ExternalID, recs); derr != nil {
		o.Logger.Debug("auto-optimiser: recommendation details not read", zap.String("error", safeErr(derr)))
	}
	cur, _ := a.Metadata["currency"].(string)
	mode := RecMode(ctx, o.H.DB, a.TenantID)
	var prof *Profile
	open := map[string]bool{}
	for _, r := range recs {
		if skippedRecs[r.Type] {
			continue
		}
		key := KindRecommendation + ":" + r.ResourceName
		open[key] = true
		if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
			continue
		}
		card := Change{CampaignID: r.CampaignID, Kind: KindRecommendation, Key: key, Status: ChangePending, RecType: r.Type,
			Title: recTitle(r.Type), Spend: changesSpend(r.Type), Impact: impactOf(r, cur), Undo: recUndo(r)}
		card.Points = ImpactLines(card.Impact)
		if why, ok := guideRecs[r.Type]; ok {
			card.Status, card.Error, card.Steps = ChangeManual, why, []string{"Open Google's recommendations in Google Ads, review it and apply or dismiss it there."}
			o.log(ctx, a, card)
			continue
		}
		if applyRecs[r.Type] && mode == RecModeAuto {
			if prof == nil && r.Type == "CALL_ASSET" {
				p := loadProfile(ctx, t, o.H.facts(t.ID), nil)
				prof = &p
			}
			if c, ok := o.applyNoSpend(ctx, ads, a, r, key, prof); ok {
				o.log(ctx, a, c)
				continue
			}
			// Undo could not be prepared (a read failed, no phone number): the owner decides.
		}
		o.log(ctx, a, card)
	}
	return o.expire(ctx, a, open)
}

// recUndo keeps what Approve needs on a card: the recommendation and the details it was read with.
func recUndo(r google.Recommendation) map[string]any {
	m := map[string]any{"recommendation": r.ResourceName, "type": r.Type}
	for k, v := range map[string]string{"campaign_id": r.CampaignID, "ad_group_id": r.AdGroupID, "ad_id": r.AdID, "budget": r.BudgetResource} {
		if v != "" {
			m[k] = v
		}
	}
	if r.CurrentBudgetMicros > 0 {
		m["current_micros"] = strconv.FormatInt(r.CurrentBudgetMicros, 10)
	}
	if r.RecommendedBudgetMicros > 0 {
		m["recommended_micros"] = strconv.FormatInt(r.RecommendedBudgetMicros, 10)
	}
	return m
}

// recOf rebuilds the recommendation a card was made from.
func recOf(c Change) google.Recommendation {
	s := func(k string) string { v, _ := c.Undo[k].(string); return v }
	n := func(k string) int64 { v, _ := strconv.ParseInt(s(k), 10, 64); return v }
	return google.Recommendation{ResourceName: s("recommendation"), Type: s("type"), CampaignID: s("campaign_id"), AdGroupID: s("ad_group_id"),
		AdID: s("ad_id"), BudgetResource: s("budget"), CurrentBudgetMicros: n("current_micros"), RecommendedBudgetMicros: n("recommended_micros")}
}

// expire marks listed recommendations (cards and Google Ads steps) Google stopped proposing.
func (o *AutoOptimiser) expire(ctx context.Context, a *ent.ConnectedAccount, open map[string]bool) error {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("kind", KindRecommendation),
			auditlog.Or(payloadIs("status", ChangePending), payloadIs("status", ChangeManual))).
		Limit(300).All(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c := changeOf(r)
		if c.Kind == KindRecommendation && (c.Status == ChangePending || c.Status == ChangeManual) && !open[c.Key] {
			c.Status = ChangeExpired
			_, _ = r.Update().SetPayload(c.payload()).Save(ctx)
		}
	}
	return nil
}

// errNoUndo is a no-spend recommendation whose Undo could not be prepared.
var errNoUndo = errors.New("the change could not be prepared for Undo")

// applyNoSpend applies a no-spend recommendation with its Undo; ok false when it was not sent
// (the Undo could not be prepared), so it becomes a card. A refusal is a failed change.
func (o *AutoOptimiser) applyNoSpend(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, r google.Recommendation, key string, p *Profile) (Change, bool) {
	ch := Change{CampaignID: r.CampaignID, Kind: KindRecAssets, Key: key, RecType: r.Type, Title: "Applied: " + lowerFirst(recTitle(r.Type))}
	undo, points, err := applyWithUndo(ctx, ads, a.ExternalID, r, p)
	switch {
	case errors.Is(err, errNoUndo):
		return ch, false
	case err != nil:
		ch.Status, ch.Error = ChangeFailed, safeErr(err)
	default:
		ch.Status, ch.Points, ch.Undo = ChangeApplied, points, undo
	}
	return ch, true
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// applyWithUndo applies r and returns what Undo needs. errNoUndo means nothing was sent.
func applyWithUndo(ctx context.Context, ads google.Ads, cid string, r google.Recommendation, p *Profile) (map[string]any, []string, error) {
	switch r.Type {
	case "SITELINK_ASSET", "CALLOUT_ASSET", "CALL_ASSET":
		var params map[string]any
		if r.Type == "CALL_ASSET" {
			// Google's call asset recommendation carries no number: the business's own goes in.
			if p == nil || r.CampaignID == "" {
				return nil, nil, errNoUndo
			}
			phone := google.NormalisePhone(p.Phone, dialCode(p.Country))
			cc := p.Country
			if phone == "" || len(cc) != 2 {
				return nil, nil, errNoUndo
			}
			params = map[string]any{"callAsset": map[string]any{"adAssetApplyParameters": map[string]any{
				"newAssets": []any{map[string]any{"callAsset": map[string]any{"countryCode": cc, "phoneNumber": phone}}}, "scope": "CAMPAIGN"}}}
		}
		var campBefore, custBefore []string
		var err error
		if r.CampaignID != "" {
			if campBefore, err = ads.CampaignAssetLinks(ctx, cid, r.CampaignID); err != nil {
				return nil, nil, errNoUndo
			}
		}
		if custBefore, err = ads.CustomerAssetLinks(ctx, cid); err != nil {
			return nil, nil, errNoUndo
		}
		if err := ads.ApplyRecommendationWith(ctx, cid, r.ResourceName, params); err != nil {
			return nil, nil, err
		}
		undo := map[string]any{}
		n := 0
		if r.CampaignID != "" {
			after, _ := ads.CampaignAssetLinks(ctx, cid, r.CampaignID)
			if added := newOnes(campBefore, after); len(added) > 0 {
				undo["campaign_assets"], n = added, n+len(added)
			}
		}
		after, _ := ads.CustomerAssetLinks(ctx, cid)
		if added := newOnes(custBefore, after); len(added) > 0 {
			undo["customer_assets"], n = added, n+len(added)
		}
		if len(undo) == 0 {
			undo = nil
		}
		return undo, []string{fmt.Sprintf("%d new assets", n)}, nil
	case "RESPONSIVE_SEARCH_AD_ASSET", "RESPONSIVE_SEARCH_AD_IMPROVE_AD_STRENGTH":
		if r.AdID == "" {
			return nil, nil, errNoUndo
		}
		before, err := ads.ResponsiveAdTexts(ctx, cid, r.AdID)
		if err != nil || len(before.Headlines) == 0 {
			return nil, nil, errNoUndo
		}
		if err := ads.ApplyRecommendationWith(ctx, cid, r.ResourceName, nil); err != nil {
			return nil, nil, err
		}
		points := []string{fmt.Sprintf("Search ad %s: Google's headlines and descriptions added", r.AdID)}
		if now, err := ads.ResponsiveAdTexts(ctx, cid, r.AdID); err == nil {
			points = []string{fmt.Sprintf("Search ad %s: %d to %d headlines, %d to %d descriptions", r.AdID,
				len(before.Headlines), len(now.Headlines), len(before.Descriptions), len(now.Descriptions))}
		}
		return map[string]any{"ad_id": r.AdID, "headlines": before.Headlines, "descriptions": before.Descriptions}, points, nil
	case "RESPONSIVE_SEARCH_AD":
		if r.AdGroupID == "" {
			return nil, nil, errNoUndo
		}
		before, err := ads.AdGroupAds(ctx, cid, r.AdGroupID)
		if err != nil {
			return nil, nil, errNoUndo
		}
		if err := ads.ApplyRecommendationWith(ctx, cid, r.ResourceName, nil); err != nil {
			return nil, nil, err
		}
		after, _ := ads.AdGroupAds(ctx, cid, r.AdGroupID)
		added := newOnes(before, after)
		if len(added) == 0 {
			return nil, []string{"Google added the ad"}, nil
		}
		return map[string]any{"ad_group_ads": added}, []string{fmt.Sprintf("%d new search ad", len(added))}, nil
	case "OPTIMIZE_AD_ROTATION":
		if r.AdGroupID == "" {
			return nil, nil, errNoUndo
		}
		prev, err := ads.AdGroupRotation(ctx, cid, r.AdGroupID)
		if err != nil || (prev != "OPTIMIZE" && prev != "ROTATE_FOREVER") {
			return nil, nil, errNoUndo
		}
		if err := ads.ApplyRecommendationWith(ctx, cid, r.ResourceName, nil); err != nil {
			return nil, nil, err
		}
		return map[string]any{"ad_group_id": r.AdGroupID, "rotation": prev}, []string{"Ad rotation: " + strings.ToLower(words(prev)) + " to optimised"}, nil
	}
	return nil, nil, errNoUndo
}

func newOnes(before, after []string) []string {
	var out []string
	for _, l := range after {
		if !slices.Contains(before, l) {
			out = append(out, l)
		}
	}
	return out
}

// undoRecommendation takes an applied recommendation back. Old records (campaign assets only)
// undo the same way.
func undoRecommendation(ctx context.Context, ads google.Ads, cid string, c Change) error {
	u := c.Undo
	var errs []error
	did := false
	if l := strsOf(u["campaign_assets"]); len(l) > 0 {
		errs, did = append(errs, ads.RemoveCampaignAssets(ctx, cid, l)), true
	}
	if l := strsOf(u["customer_assets"]); len(l) > 0 {
		errs, did = append(errs, ads.RemoveCustomerAssets(ctx, cid, l)), true
	}
	if l := strsOf(u["ad_group_ads"]); len(l) > 0 {
		errs, did = append(errs, ads.RemoveAdGroupAds(ctx, cid, l)), true
	}
	if id, _ := u["ad_id"].(string); id != "" && u["headlines"] != nil {
		t := google.AdTexts{Headlines: mapsOf(u["headlines"]), Descriptions: mapsOf(u["descriptions"])}
		errs, did = append(errs, ads.SetResponsiveAdTexts(ctx, cid, id, t)), true
	}
	if g, _ := u["ad_group_id"].(string); g != "" {
		if mode, _ := u["rotation"].(string); mode != "" {
			errs, did = append(errs, ads.SetAdGroupRotation(ctx, cid, g, mode)), true
		}
	}
	if b, _ := u["budget"].(string); b != "" {
		if m, _ := strconv.ParseInt(fmt.Sprint(u["undo_micros"]), 10, 64); m > 0 {
			// Recommendations are about daily budgets (plan O's SetBudgetAmount, amount in units).
			errs, did = append(errs, ads.SetBudgetAmount(ctx, cid, b, "DAILY", float64(m)/1e6)), true
		}
	}
	if !did {
		return errNotNow
	}
	return errors.Join(errs...)
}

func mapsOf(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	if m, ok := v.([]map[string]any); ok {
		return m
	}
	return out
}

// canUndoRec reports a recommendation record whose Undo holds something to take back.
func canUndoRec(u map[string]any) bool {
	for _, k := range []string{"campaign_assets", "customer_assets", "ad_group_ads", "headlines", "rotation", "undo_micros"} {
		if u[k] != nil {
			return true
		}
	}
	return false
}

// CapError is a budget raise above the business's Run ads cap (409 over_cap).
type CapError struct{ Msg string }

func (e *CapError) Error() string { return e.Msg }

// ApproveRec applies a recommendation card the owner approved: a no-spend one with its Undo, a
// budget within the Run ads cap (with Undo back to the old amount), anything else as Google
// proposed it.
func (o *AutoOptimiser) ApproveRec(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, c Change) (Change, error) {
	r := recOf(c)
	if c.Kind != KindRecommendation || c.Status != ChangePending || r.ResourceName == "" {
		return c, errNotNow
	}
	keep := func(extra map[string]any) {
		for k, v := range extra {
			c.Undo[k] = v
		}
	}
	switch {
	case applyRecs[r.Type]:
		var prof *Profile
		if r.Type == "CALL_ASSET" {
			if t, err := o.H.DB.Tenant.Get(ctx, a.TenantID); err == nil {
				p := loadProfile(ctx, t, o.H.facts(t.ID), nil)
				prof = &p
			}
		}
		undo, points, err := applyWithUndo(ctx, ads, a.ExternalID, r, prof)
		if errors.Is(err, errNoUndo) {
			if r.Type == "CALL_ASSET" {
				return c, errors.New("add your business phone number in Settings, Business profile first: Google's call asset suggestion carries no number")
			}
			err = ads.ApplyRecommendation(ctx, a.ExternalID, r.ResourceName)
			if err != nil {
				return c, err
			}
			c.Status = ChangeApproved // applied as proposed; nothing to undo with
			return c, nil
		}
		if err != nil {
			return c, err
		}
		keep(undo)
		c.Points = append(c.Points, points...)
	case budgetRecs[r.Type] || raiseRecs[r.Type]:
		target, cap, err := o.budgetTarget(ctx, a, r)
		if err != nil {
			return c, err
		}
		var params map[string]any
		if target > 0 {
			params = map[string]any{"campaignBudget": map[string]any{"newBudgetAmountMicros": strconv.FormatInt(target, 10)}}
		}
		if err := ads.ApplyRecommendationWith(ctx, a.ExternalID, r.ResourceName, params); err != nil {
			return c, err
		}
		cur, _ := a.Metadata["currency"].(string)
		if target > 0 {
			c.Points = append(c.Points, fmt.Sprintf("Daily budget set to %s %.2f", cur, units(target)))
			if cap > 0 && target == cap && r.RecommendedBudgetMicros > cap {
				c.Points = append(c.Points, "Held at your Run ads cap instead of Google's "+fmt.Sprintf("%s %.2f", cur, units(r.RecommendedBudgetMicros)))
			}
		}
		if r.BudgetResource != "" && r.CurrentBudgetMicros > 0 {
			keep(map[string]any{"undo_micros": strconv.FormatInt(r.CurrentBudgetMicros, 10)})
		}
	default:
		if err := ads.ApplyRecommendation(ctx, a.ExternalID, r.ResourceName); err != nil {
			return c, err
		}
		c.Status = ChangeApproved
		return c, nil
	}
	c.Status = ChangeApplied
	if !canUndoRec(c.Undo) {
		c.Status = ChangeApproved
	}
	return c, nil
}

// budgetTarget is the daily amount (micros) a budget recommendation may set: Google's, held at
// the business's Run ads cap. 0 applies it as Google proposed (no cap, or a type without an amount
// that the cap allows). cap is the cap in micros (0 for none).
func (o *AutoOptimiser) budgetTarget(ctx context.Context, a *ent.ConnectedAccount, r google.Recommendation) (target, cap int64, err error) {
	cur, _ := a.Metadata["currency"].(string)
	// One rule for every raise (owner, 2026-12-01): the budget card's whole-campaign check, so a
	// recommendation can never let the campaign spend more in total than the Run ads cap.
	if o.H.RaiseCheck != nil && r.CampaignID != "" && r.RecommendedBudgetMicros > 0 {
		refusal, err := o.H.RaiseCheck(ctx, a.TenantID, a.ID.String(), r.CampaignID, units(r.RecommendedBudgetMicros))
		if err != nil {
			return 0, 0, err
		}
		if refusal != "" {
			return 0, 0, &CapError{Msg: refusal}
		}
		return r.RecommendedBudgetMicros, 0, nil
	}
	cap, set, err := o.H.dailyCapMicros(ctx, a.TenantID, cur)
	if err != nil {
		return 0, 0, err
	}
	if !set {
		return r.RecommendedBudgetMicros, 0, nil
	}
	if r.RecommendedBudgetMicros <= 0 {
		return 0, cap, &CapError{Msg: fmt.Sprintf("Google gave no amount for this budget change, so MarketFlow cannot keep it within your Run ads cap (%s %.2f a day). Make the change in Google Ads, or raise the cap in Settings, Run ads.", cur, units(cap))}
	}
	if r.RecommendedBudgetMicros <= cap {
		return r.RecommendedBudgetMicros, cap, nil
	}
	if r.CurrentBudgetMicros >= cap {
		return 0, cap, &CapError{Msg: fmt.Sprintf("The budget is already at your Run ads cap (%s %.2f a day). Raise the cap in Settings, Run ads to approve more.", cur, units(cap))}
	}
	return cap, cap, nil
}

// dailyCapMicros is the business's Run ads cap as a daily amount in the ad account's currency
// (micros): its total cap spread over its run days. set false when it has no cap.
func (h *Handler) dailyCapMicros(ctx context.Context, tid uuid.UUID, accountCurrency string) (int64, bool, error) {
	t, err := h.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return 0, false, err
	}
	s, _ := runads.Load(ctx, h.DB, t)
	total, from := int64(0), ""
	switch {
	case s.TotalCapSet:
		total, from = s.TotalCap, s.AmountsCurrency
		if from == "" && h.Currency != nil {
			from = h.Currency(ctx, tid)
		}
	case s.TotalCapKES > 0:
		total, from = s.TotalCapKES, "KES"
	}
	if total <= 0 {
		return 0, false, nil
	}
	days := max(1, s.Days)
	daily := float64(total) / float64(days)
	to := strings.ToUpper(strings.TrimSpace(accountCurrency))
	from = strings.ToUpper(strings.TrimSpace(from))
	if from != "" && to != "" && from != to {
		a, ok1 := h.kesPer(ctx, from)
		b, ok2 := h.kesPer(ctx, to)
		if !ok1 || !ok2 {
			return 0, true, &CapError{Msg: "Your Run ads cap is in " + from + " and today's rate to " + to + " could not be read, so the budget change waits. Try again later."}
		}
		daily = daily * a / b
	}
	// Rounded down to the cent: a converted cap never allows more than the owner said.
	return int64(math.Floor(daily*100)) * 1e4, true, nil
}

// kesPer is how many KES one unit of cur is worth (1 for KES).
func (h *Handler) kesPer(ctx context.Context, cur string) (float64, bool) {
	if cur == "KES" {
		return 1, true
	}
	if h.KESPer == nil {
		return 0, false
	}
	r, err := h.KESPer(ctx, cur)
	if err != nil || r <= 0 || math.IsNaN(r) || math.IsInf(r, 0) {
		return 0, false
	}
	return r, true
}

// dialCode is a country's calling code (MarketFlow's countries; Kenya when unknown, as
// tenant.CleanPhone assumes).
func dialCode(iso2 string) string {
	if c := dialCodes[strings.ToUpper(iso2)]; c != "" {
		return c
	}
	return "254"
}

var dialCodes = map[string]string{"KE": "254", "UG": "256", "TZ": "255", "RW": "250", "BI": "257", "ET": "251", "SO": "252",
	"DJ": "253", "SS": "211", "CD": "243", "NG": "234", "GH": "233", "ZA": "27", "ZM": "260", "MW": "265", "US": "1", "CA": "1",
	"GB": "44", "AE": "971", "IN": "91", "DE": "49", "FR": "33", "NL": "31"}
