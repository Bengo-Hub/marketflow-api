package adcampaigns

import (
	"context"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/platform/adlinks"
)

// Fix is one reason a campaign is stuck or limited, in plain words, with what to do.
type Fix struct {
	Code string `json:"code"`
	// Severity is blocking (it does not run), limiting (it runs less) or info.
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Fix      string `json:"fix"`
	// Link opens the Google Ads page the fix is done on, in the right account (adlinks).
	Link      string `json:"link,omitempty"`
	LinkLabel string `json:"link_label,omitempty"`
	// Steps are what the owner does, in order, and Links the pages they do it on (adsmanager.Remedy).
	Steps []string                `json:"steps,omitempty"`
	Links []adsmanager.RemedyLink `json:"links,omitempty"`
	// Said is the platform's own answer, word for word, when there is one.
	Said *adsmanager.Said `json:"said,omitempty"`
}

const (
	sevBlocking = "blocking"
	sevLimiting = "limiting"
	sevInfo     = "info"
)

// googleReasonFixes maps Google's CampaignPrimaryStatusReason (API v26 enum, read 2026-11-29)
// to plain words. A reason not listed shows as Google's own words with a generic fix.
var googleReasonFixes = map[string]Fix{
	"CAMPAIGN_PAUSED":                        {Severity: sevBlocking, Title: "The campaign is paused", Fix: "Resume it here or in Google Ads."},
	"CAMPAIGN_REMOVED":                       {Severity: sevBlocking, Title: "The campaign was removed", Fix: "Create a new campaign; a removed one cannot run again."},
	"CAMPAIGN_ENDED":                         {Severity: sevBlocking, Title: "The end date has passed", Fix: "Set a later end date in Google Ads, or run the ad again from MarketFlow."},
	"CAMPAIGN_PENDING":                       {Severity: sevInfo, Title: "The start date is in the future", Fix: "Nothing to do; it starts on its start date."},
	"CAMPAIGN_DRAFT":                         {Severity: sevBlocking, Title: "The campaign is still a draft", Fix: "Open it in Google Ads and publish it."},
	"BIDDING_STRATEGY_MISCONFIGURED":         {Severity: sevBlocking, Title: "The bidding settings are wrong", Fix: "In Google Ads, open Settings, Bidding. Use Maximise conversions with no target while the campaign is new, and check the conversion goals it uses are active."},
	"BIDDING_STRATEGY_LIMITED":               {Severity: sevLimiting, Title: "Bidding is limited, usually by too little conversion data", Fix: "Map MarketFlow leads to a Google Ads conversion (Settings, Integrations, Google Ads) and remove any target CPA or ROAS until it has conversions."},
	"BIDDING_STRATEGY_LEARNING":              {Severity: sevInfo, Title: "Google is still learning", Fix: "Leave the budget and settings unchanged for one to two weeks; Performance Max needs up to six weeks to settle."},
	"BIDDING_STRATEGY_CONSTRAINED":           {Severity: sevLimiting, Title: "The CPA or ROAS target holds it back", Fix: "Loosen or remove the target in Settings, Bidding."},
	"BUDGET_CONSTRAINED":                     {Severity: sevLimiting, Title: "The budget limits it", Fix: "Raise the daily budget towards Google's recommendation; the campaign misses people it could reach."},
	"BUDGET_MISCONFIGURED":                   {Severity: sevBlocking, Title: "The budget settings are wrong", Fix: "Open the budget in Google Ads and check the amount, the dates of a campaign total, and that it is not shared with a removed campaign."},
	"SEARCH_VOLUME_LIMITED":                  {Severity: sevLimiting, Title: "Few people search for what it targets", Fix: "Add broader search themes or keywords, or widen the locations."},
	"AD_GROUPS_PAUSED":                       {Severity: sevBlocking, Title: "Every ad group is paused", Fix: "Enable at least one ad group."},
	"NO_AD_GROUPS":                           {Severity: sevBlocking, Title: "The campaign has no ad groups", Fix: "Add an ad group with ads."},
	"KEYWORDS_PAUSED":                        {Severity: sevBlocking, Title: "Every keyword is paused", Fix: "Enable some keywords."},
	"NO_KEYWORDS":                            {Severity: sevBlocking, Title: "The campaign has no keywords", Fix: "Add keywords to an ad group."},
	"AD_GROUP_ADS_PAUSED":                    {Severity: sevBlocking, Title: "Every ad is paused", Fix: "Enable at least one ad."},
	"NO_AD_GROUP_ADS":                        {Severity: sevBlocking, Title: "The campaign has no ads", Fix: "Add an ad."},
	"HAS_ADS_LIMITED_BY_POLICY":              {Severity: sevLimiting, Title: "Some ads are limited by Google's policies", Fix: "Open Ads in Google Ads, read the policy detail and edit the ad or ask for a review."},
	"HAS_ADS_DISAPPROVED":                    {Severity: sevLimiting, Title: "Some ads were disapproved", Fix: "Open Ads in Google Ads, fix what the policy detail names and resubmit."},
	"MOST_ADS_UNDER_REVIEW":                  {Severity: sevInfo, Title: "Google is still reviewing the ads", Fix: "Reviews usually take up to a day. Nothing to do yet."},
	"MISSING_LEAD_FORM_EXTENSION":            {Severity: sevBlocking, Title: "A lead form goal without a lead form", Fix: "Add a lead form asset, or change the campaign goal."},
	"MISSING_CALL_EXTENSION":                 {Severity: sevBlocking, Title: "A calls goal without a phone number", Fix: "Add a call asset with your number, or change the campaign goal."},
	"LEAD_FORM_EXTENSION_UNDER_REVIEW":       {Severity: sevInfo, Title: "The lead form is under review", Fix: "Nothing to do yet."},
	"LEAD_FORM_EXTENSION_DISAPPROVED":        {Severity: sevBlocking, Title: "The lead form was disapproved", Fix: "Fix the lead form (privacy link, questions) and resubmit."},
	"CALL_EXTENSION_UNDER_REVIEW":            {Severity: sevInfo, Title: "The call asset is under review", Fix: "Nothing to do yet."},
	"CALL_EXTENSION_DISAPPROVED":             {Severity: sevBlocking, Title: "The call asset was disapproved", Fix: "Check the phone number is yours and reachable, then resubmit."},
	"MISSING_LOCATION_TARGETING":             {Severity: sevBlocking, Title: "No location is targeted", Fix: "Add the country or towns you serve in Settings, Locations."},
	"CAMPAIGN_GROUP_PAUSED":                  {Severity: sevBlocking, Title: "Its campaign group is paused", Fix: "Enable the campaign group."},
	"CAMPAIGN_GROUP_ALL_GROUP_BUDGETS_ENDED": {Severity: sevBlocking, Title: "Every group budget has ended", Fix: "Add a new group budget."},
	"APP_NOT_RELEASED":                       {Severity: sevBlocking, Title: "The app is not released in the targeted countries", Fix: "Release the app there, or change the countries."},
	"APP_PARTIALLY_RELEASED":                 {Severity: sevLimiting, Title: "The app is released in only some targeted countries", Fix: "Release it in the rest, or drop those countries."},
	"HAS_ASSET_GROUPS_DISAPPROVED":           {Severity: sevLimiting, Title: "An asset group was disapproved", Fix: "Open this campaign: \"Google assets\" names each item and Google's reason. Change those items."},
	"HAS_ASSET_GROUPS_LIMITED_BY_POLICY":     {Severity: sevLimiting, Title: "An asset group is limited by policy", Fix: "It still shows, but not to everyone. Open this campaign: \"Google assets\" names each item and Google's reason."},
	"MOST_ASSET_GROUPS_UNDER_REVIEW":         {Severity: sevInfo, Title: "Google is still reviewing the asset groups", Fix: "Reviews usually take up to a day."},
	"NO_ASSET_GROUPS":                        {Severity: sevBlocking, Title: "The campaign has no asset groups", Fix: "Add an asset group with headlines, descriptions, pictures, a logo and a video."},
	"ASSET_GROUPS_PAUSED":                    {Severity: sevBlocking, Title: "Every asset group is paused", Fix: "Enable at least one asset group."},
}

// googleFixes turns a campaign's primary status reasons into fixes, blocking first.
func googleFixes(reasons []string) []Fix {
	out := []Fix{}
	for _, r := range reasons {
		f, ok := googleReasonFixes[r]
		if !ok {
			f = Fix{Severity: sevInfo, Title: humanWord(r), Fix: "Open the campaign in Google Ads to see what this means for it."}
		}
		f.Code = r
		out = append(out, f)
	}
	sortFixes(out)
	return out
}

// metaStatusFixes maps a Meta campaign's effective_status (the enum metaStatus already reads)
// to plain words. ACTIVE and the removed states need no fix.
var metaStatusFixes = map[string]Fix{
	"PAUSED":               {Severity: sevBlocking, Title: "The campaign is paused", Fix: "Resume it here or in Meta Ads Manager."},
	"ADSET_PAUSED":         {Severity: sevBlocking, Title: "Its ad sets are paused", Fix: "Turn on at least one ad set in Meta Ads Manager."},
	"CAMPAIGN_PAUSED":      {Severity: sevBlocking, Title: "The campaign is paused", Fix: "Resume it here or in Meta Ads Manager."},
	"PENDING_BILLING_INFO": {Severity: sevBlocking, Title: "Meta needs a payment method", Fix: "Add a card in Meta's Billing and payments for this ad account; nothing runs until one is there."},
	"WITH_ISSUES":          {Severity: sevLimiting, Title: "Meta found a problem with an ad set or ad", Fix: "Open the campaign in Ads Manager; the issue shows in red on the ad set or ad, with what to change."},
	"DISAPPROVED":          {Severity: sevBlocking, Title: "An ad was rejected", Fix: "Read Meta's reason on the ad in Ads Manager, edit what it names, or ask for another review from Account Quality."},
	"IN_PROCESS":           {Severity: sevInfo, Title: "Meta is still processing a change", Fix: "Nothing to do yet; it usually takes a few minutes."},
	"PENDING_REVIEW":       {Severity: sevInfo, Title: "Meta is reviewing the ads", Fix: "Reviews usually take up to a day. Nothing to do yet."},
	"PREAPPROVED":          {Severity: sevInfo, Title: "Approved, waiting to start", Fix: "Nothing to do; it starts on its start date."},
}

// tiktokStatusFixes maps a TikTok campaign's secondary_status (Business API v1.3 enum) to plain
// words. CAMPAIGN_STATUS_ENABLE and the delete states need no fix.
var tiktokStatusFixes = map[string]Fix{
	"CAMPAIGN_STATUS_DISABLE":               {Severity: sevBlocking, Title: "The campaign is paused", Fix: "Resume it here or in TikTok Ads Manager."},
	"CAMPAIGN_STATUS_BUDGET_EXCEED":         {Severity: sevBlocking, Title: "The campaign budget is used up", Fix: "Raise the campaign budget in TikTok Ads Manager, or run the ad again from MarketFlow."},
	"CAMPAIGN_STATUS_REVIEW_DISAPPROVED":    {Severity: sevBlocking, Title: "An ad was rejected", Fix: "Open the ad in TikTok Ads Manager, read the rejection reason, edit what it names and submit it again."},
	"CAMPAIGN_STATUS_AD_UNAVAILABLE":        {Severity: sevBlocking, Title: "No ad in it can run", Fix: "Open its ad groups in TikTok Ads Manager and turn on or fix at least one ad."},
	"CAMPAIGN_STATUS_ADVERTISER_AUDIT":      {Severity: sevInfo, Title: "TikTok is reviewing the ads account", Fix: "A new account's review usually takes up to a day. Nothing to do yet."},
	"CAMPAIGN_STATUS_ADVERTISER_AUDIT_DENY": {Severity: sevBlocking, Title: "TikTok did not approve the ads account", Fix: "Open Account info in TikTok Ads Manager, read the reason, correct the business details and submit them again."},
	"ADVERTISER_CONTRACT_PENDING":           {Severity: sevBlocking, Title: "The ads account setup is not finished", Fix: "Open TikTok Ads Manager and finish the account setup and its agreement; nothing runs until then."},
	"CAMPAIGN_STATUS_AWAITING_RELEASE":      {Severity: sevInfo, Title: "Waiting to start", Fix: "Nothing to do; it starts on its schedule."},
}

// statusFixes turns one platform status into a fix with its steps and the page they are done on.
func statusFixes(table map[string]Fix, status, link, label string) []Fix {
	f, ok := table[status]
	if !ok {
		return nil
	}
	f.Code = status
	if f.Severity != sevInfo && link != "" {
		f.Link, f.LinkLabel = link, label
	}
	return []Fix{guide(f)}
}

func sortFixes(fs []Fix) {
	rank := map[string]int{sevBlocking: 0, sevLimiting: 1, sevInfo: 2}
	for i := 1; i < len(fs); i++ {
		for j := i; j > 0 && rank[fs[j].Severity] < rank[fs[j-1].Severity]; j-- {
			fs[j], fs[j-1] = fs[j-1], fs[j]
		}
	}
}

// healthFixes reads what the settings say: a campaign limited to lapsed customers without a big
// enough list does not run, and a Poor ad strength serves less. Only a campaign that delivers
// nothing, or is limited, is worth the extra reads.
func healthFixes(h google.CampaignHealth, impressions int64) []Fix {
	var out []Fix
	if h.RetentionTarget == "TARGET_SPECIFIC" {
		out = append(out, Fix{Code: "RETENTION_ONLY", Severity: sevBlocking,
			Title: "It only bids for lapsed customers",
			Fix: "Customer retention is set to lapsed customers only, which needs a customer list with at least 100 active people; " +
				"without one the campaign does not run. In Google Ads open Settings, Customer acquisition and retention, and untick " +
				"the lapsed customers only option (or turn customer retention off), so it reaches new and existing customers."})
	}
	if h.AcquisitionTarget == "TARGET_SPECIFIC" {
		out = append(out, Fix{Code: "NEW_CUSTOMERS_ONLY", Severity: sevLimiting,
			Title: "It only bids for new customers",
			Fix:   "Only new customers is on, which needs enough conversion data or a customer list to tell people apart. For a new account choose to bid higher for new customers instead, so it can still reach everyone."})
	}
	for _, g := range h.AssetGroups {
		switch g.AdStrength {
		case "POOR", "AVERAGE":
			sev := sevLimiting
			name := g.Name
			if name == "" {
				name = "An asset group"
			}
			out = append(out, Fix{Code: "AD_STRENGTH_" + g.AdStrength, Severity: sev,
				Title: name + " has " + strings.ToLower(g.AdStrength) + " ad strength",
				Fix: "Google shows ads with few assets less. Add up to 15 headlines (11 or more), 4 or 5 descriptions, 2 or more long headlines, " +
					"landscape, square and portrait pictures, a logo and your own videos in horizontal, square and vertical shapes."})
		}
	}
	if impressions == 0 && len(out) == 0 {
		out = append(out, Fix{Code: "NO_IMPRESSIONS", Severity: sevInfo, Title: "No impressions in this period",
			Fix: "Check billing is set up in Google Ads, that the dates include today, and that the ads were approved."})
	}
	return out
}

// Diagnoser is a Source that can read why one campaign is stuck or about to stop: Google below,
// Meta in account_limit.go.
type Diagnoser interface {
	Diagnose(ctx context.Context, acc *ent.ConnectedAccount, externalID string, row Row) []Fix
}

// Diagnose reads the campaign's goal settings and asset groups when it is not serving fully.
func (s googleSource) Diagnose(ctx context.Context, acc *ent.ConnectedAccount, externalID string, row Row) []Fix {
	if row.Status == StatusRemoved || row.Status == StatusPaused || row.Status == StatusCompleted {
		return nil
	}
	ads, err := s.ads(ctx, acc)
	if err != nil {
		return nil
	}
	h, err := ads.CampaignHealth(ctx, acc.ExternalID, externalID)
	if err != nil {
		return nil
	}
	fixes := healthFixes(h, row.Impressions)
	if h.GoalsErr != "" {
		msg := h.GoalsErr
		if len(msg) > 240 {
			msg = msg[:240]
		}
		fixes = append(fixes, Fix{Code: "GOAL_SETTINGS_UNREAD", Severity: sevInfo,
			Title: "The campaign's customer settings could not be read",
			Fix:   "Check Settings, Customer acquisition and Customer retention in Google Ads yourself. Google said: " + msg})
	}
	return withGoogleLinks(fixes, acc.ExternalID, externalID)
}

// googleFixPage is the Google Ads page each fix is done on: settings (bidding, budget, dates,
// locations, goals), asset groups, ads or the campaign's assets. Unlisted codes open the campaign.
var googleFixPage = map[string]string{
	"CAMPAIGN_ENDED": "settings", "BIDDING_STRATEGY_MISCONFIGURED": "settings", "BIDDING_STRATEGY_LIMITED": "settings",
	"BIDDING_STRATEGY_CONSTRAINED": "settings", "BUDGET_CONSTRAINED": "settings", "BUDGET_MISCONFIGURED": "settings",
	"MISSING_LOCATION_TARGETING": "settings", "RETENTION_ONLY": "settings", "NEW_CUSTOMERS_ONLY": "settings",
	"GOAL_SETTINGS_UNREAD":         "settings",
	"HAS_ASSET_GROUPS_DISAPPROVED": "groups", "HAS_ASSET_GROUPS_LIMITED_BY_POLICY": "groups", "NO_ASSET_GROUPS": "groups",
	"ASSET_GROUPS_PAUSED": "groups", "AD_STRENGTH_POOR": "groups", "AD_STRENGTH_AVERAGE": "groups",
	"HAS_ADS_LIMITED_BY_POLICY": "ads", "HAS_ADS_DISAPPROVED": "ads", "AD_GROUP_ADS_PAUSED": "ads", "NO_AD_GROUP_ADS": "ads",
	"MISSING_LEAD_FORM_EXTENSION": "assets", "MISSING_CALL_EXTENSION": "assets", "LEAD_FORM_EXTENSION_DISAPPROVED": "assets",
	"CALL_EXTENSION_DISAPPROVED": "assets",
}

// withGoogleLinks gives each fix the exact Google Ads page for this account and campaign.
func withGoogleLinks(fixes []Fix, customerID, campaignID string) []Fix {
	for i := range fixes {
		f := &fixes[i]
		if f.Severity == sevInfo && f.Code != "GOAL_SETTINGS_UNREAD" && f.Code != "NO_IMPRESSIONS" {
			continue // nothing to do there
		}
		switch googleFixPage[f.Code] {
		case "settings":
			f.Link, f.LinkLabel = adlinks.GoogleCampaignSettings(customerID, campaignID), "Open campaign settings"
		case "groups":
			f.Link, f.LinkLabel = adlinks.GoogleAssetGroups(customerID, campaignID), "Open asset groups"
		case "ads":
			f.Link, f.LinkLabel = adlinks.Google("ads", customerID, "campaignId", campaignID), "Open the ads"
		case "assets":
			f.Link, f.LinkLabel = adlinks.GoogleCampaignAssets(customerID, campaignID), "Open the campaign's assets"
		default:
			f.Link, f.LinkLabel = adlinks.GoogleCampaign(customerID, campaignID), "Open the campaign"
		}
		*f = guide(*f)
	}
	return fixes
}
