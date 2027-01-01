package adcampaigns

import (
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/platform/adhealth"
)

// Steps for every state that stops or limits a campaign (owner, 2026-12-30: "for each error provide a
// solution with link to the page and steps to do on the page to solve them"). Each list starts on the
// page the fix's button opens. Read on 2026-12-31: Google Ads Help 2549115 (statuses), 6385220
// (limited by budget), 9338593 (policy details, appeals: at most 3 for an ad, 24 hours apart), 12092760
// (targets that are too tight), 10724492 (asset groups); TikTok's "Campaign statuses and definitions"
// and "One-click appeal". A state with nothing to do has no steps.
var fixSteps = map[string][]string{
	// Google
	"CAMPAIGN_PAUSED": {
		"Press Resume on this page. MarketFlow switches it on at the ad platform as well.",
		"Did MarketFlow pause it at your total limit? Raise the limit under Budget on this page first.",
	},
	"CAMPAIGN_REMOVED": {"Open the Studio or Run ads in MarketFlow and make a new campaign. Google never brings a removed one back."},
	"CAMPAIGN_ENDED": {
		"Open the campaign's settings with the button below.",
		"Find Start and end dates, choose a later end date or None, and save.",
	},
	"CAMPAIGN_DRAFT": {
		"Open the campaign with the button below.",
		"Go through the steps Google marks as unfinished and press Publish campaign.",
	},
	"BIDDING_STRATEGY_MISCONFIGURED": {
		"Open the campaign's settings with the button below and go to Bidding.",
		"Choose Conversions as the focus and leave the target cost empty while the campaign is new. Save.",
		"Open Goals in Google Ads and check that at least one conversion of this campaign is active.",
	},
	"BIDDING_STRATEGY_LIMITED": {
		"Open the campaign's settings with the button below and go to Bidding.",
		"Remove the target cost or target return, or raise the target cost by 10 to 20%. Save.",
		"In MarketFlow open Settings, Ads set-up and check that leads are reported to Google.",
	},
	"BIDDING_STRATEGY_CONSTRAINED": {
		"Open the campaign's settings with the button below and go to Bidding.",
		"Raise the target cost by 10 to 20%, lower the target return, or remove the target. Save.",
	},
	"BUDGET_CONSTRAINED": {
		"Look at Budget on this page. Raise the daily budget there if each lead is worth more than it costs.",
		"To see Google's own figure, open the settings with the button below and compare its recommended budget.",
		"Leave it as it is when the present number of leads is what you can handle.",
	},
	"BUDGET_MISCONFIGURED": {
		"Open the campaign's settings with the button below and go to Budget.",
		"Enter a daily amount of its own, not a shared budget that belongs to a removed campaign. Save.",
	},
	"SEARCH_VOLUME_LIMITED": {
		"Open the campaign with the button below.",
		"Add broader search themes or keywords, the words your customers use.",
		"Or open Settings, Locations and take in the towns around yours.",
	},
	"AD_GROUPS_PAUSED": {
		"Open the campaign with the button below and go to Ad groups.",
		"Press the grey dot beside an ad group and choose Enable.",
	},
	"NO_AD_GROUPS": {
		"Open the campaign with the button below and go to Ad groups.",
		"Press the plus button, name the ad group, add keywords and an ad, and save.",
	},
	"KEYWORDS_PAUSED": {
		"Open the campaign with the button below and go to Keywords.",
		"Press the grey dot beside the keywords you want and choose Enable.",
	},
	"NO_KEYWORDS": {
		"Open the campaign with the button below and go to Keywords.",
		"Press the plus button, choose the ad group and enter the words your customers search for. Save.",
	},
	"AD_GROUP_ADS_PAUSED": {
		"Open the ads with the button below.",
		"Press the grey dot beside an ad and choose Enable.",
	},
	"NO_AD_GROUP_ADS": {
		"Open the ads with the button below.",
		"Press the plus button, choose Responsive search ad, fill in the headlines and descriptions, and save.",
	},
	"HAS_ADS_LIMITED_BY_POLICY":          policySteps("ads", "ad"),
	"HAS_ADS_DISAPPROVED":                policySteps("ads", "ad"),
	"HAS_ASSET_GROUPS_LIMITED_BY_POLICY": policySteps("asset groups", "asset group"),
	"HAS_ASSET_GROUPS_DISAPPROVED":       policySteps("asset groups", "asset group"),
	"MISSING_LEAD_FORM_EXTENSION": {
		"In MarketFlow open Settings, Ads set-up and choose this ad account. MarketFlow can make and add the form there.",
		"Or open the campaign's assets with the button below, press the plus button and choose Lead form.",
	},
	"LEAD_FORM_EXTENSION_DISAPPROVED": {
		"Open the campaign's assets with the button below and choose the lead form.",
		"Read the reason, check that the privacy policy link opens and that no question asks for sensitive details.",
		"Save the form. Google looks at it again.",
	},
	"MISSING_CALL_EXTENSION": {
		"In MarketFlow open Settings, Ads set-up and choose this ad account. MarketFlow can add the call button there.",
		"Or open the campaign's assets with the button below, press the plus button and choose Call.",
	},
	"CALL_EXTENSION_DISAPPROVED": {
		"Open the campaign's assets with the button below and choose the call asset.",
		"Check that the number is yours, has the right country and is answered. Correct it and save.",
	},
	"MISSING_LOCATION_TARGETING": {
		"Open the campaign's settings with the button below and go to Locations.",
		"Enter the town or country you serve, choose it from the list and save.",
	},
	"CAMPAIGN_GROUP_PAUSED": {
		"Open the campaign with the button below and go to Campaign groups.",
		"Press the grey dot beside its group and choose Enable, or take the campaign out of the group.",
	},
	"CAMPAIGN_GROUP_ALL_GROUP_BUDGETS_ENDED": {
		"Open the campaign with the button below and go to Campaign groups.",
		"Open its group and add a new budget with a later end date, or take the campaign out of the group.",
	},
	"APP_NOT_RELEASED": {
		"Release the app in the countries this campaign aims at, in the app store's own console.",
		"Or open the campaign with the button below and take those countries out under Locations.",
	},
	"APP_PARTIALLY_RELEASED": {
		"Release the app in the missing countries, in the app store's own console.",
		"Or open the campaign with the button below and take those countries out under Locations.",
	},
	"NO_ASSET_GROUPS": {
		"Open the asset groups with the button below and press New asset group.",
		"Add at least 11 headlines, 2 long headlines, 4 descriptions, wide, square and tall pictures, your logo and a video. Save.",
	},
	"ASSET_GROUPS_PAUSED": {
		"Open the asset groups with the button below.",
		"Press the grey dot beside a group and choose Enable.",
	},
	"RETENTION_ONLY": {
		"Open the campaign's settings with the button below and go to Customer acquisition and retention.",
		"Untick the option for lapsed customers only, or switch customer retention off. Save.",
	},
	"NEW_CUSTOMERS_ONLY": {
		"Open the campaign's settings with the button below and go to Customer acquisition.",
		"Choose to bid higher for new customers in place of only new customers. Save.",
	},
	"AD_STRENGTH_POOR":    strengthSteps,
	"AD_STRENGTH_AVERAGE": strengthSteps,

	// Meta
	"PAUSED":       {"Press Resume on this page. MarketFlow switches it on at Meta as well."},
	"ADSET_PAUSED": adsOffSteps,
	"PENDING_BILLING_INFO": {
		"Open Meta billing with the button below and choose this ad account.",
		"Press Add payment method, or Add funds to pay before the ad runs. Pay what is still owed.",
		"The ad starts by itself within a few hours.",
	},
	"WITH_ISSUES": {
		"Open the campaign's ads with the button below.",
		"Read the red note on the ad or on its ad set and correct what it names.",
		"Press Publish there. Meta looks at the ad again.",
	},
	"DISAPPROVED": {
		"Open the campaign's ads with the button below and read Meta's reason on the ad.",
		"Is Meta right? Change what it names in the Studio and boost the new version.",
		"Is Meta wrong? Open Account Quality on Facebook, choose the ad and press Request review.",
	},
	codeNoAds: {
		"Open the campaign's ads with the button below. An empty list means nothing runs.",
		"Is an unpublished draft there? Press Review and publish.",
		"Otherwise boost the video or picture again from the Studio, then delete this empty campaign here.",
	},
	codeAdsOff: adsOffSteps,

	// TikTok
	"CAMPAIGN_STATUS_DISABLE": {"Press Resume on this page. MarketFlow switches it on at TikTok as well."},
	"CAMPAIGN_STATUS_BUDGET_EXCEED": {
		"Open the campaign with the button below and press Edit.",
		"Raise the campaign budget and save.",
	},
	"CAMPAIGN_STATUS_REVIEW_DISAPPROVED": {
		"Open the campaign with the button below and go to the Ad tab.",
		"Move the mouse over Not delivering and press View more to read the reason.",
		"Is TikTok wrong? Press Appeal, say why and submit. The answer usually comes within 24 hours, and one appeal is enough.",
		"Is TikTok right? Change what it names in the Studio and run the ad again.",
	},
	"CAMPAIGN_STATUS_AD_UNAVAILABLE": {
		"Open the campaign with the button below and go to the Ad group tab, then the Ad tab.",
		"Switch on at least one ad group and one ad. Move the mouse over the status of the others to read what stops them.",
	},
	"CAMPAIGN_STATUS_ADVERTISER_AUDIT_DENY": {
		"Open TikTok Ads Manager with the button below, press your account's name and choose Account info.",
		"Read the reason, correct the business name, website and documents, and submit them again.",
	},
	"ADVERTISER_CONTRACT_PENDING": {
		"Open TikTok Ads Manager with the button below and sign in as the owner of the ads account.",
		"Finish the steps TikTok shows, read its agreement and accept it if you agree. Only the owner can.",
	},

	// What the daily results show (adhealth)
	adhealth.CodeQuiet: {
		"Open the campaign with the button below and check that an ad in it is switched on and approved.",
		"Open billing there and check the payment method, the balance and the spending limit.",
		"All fine? Raise the budget a little or widen the area.",
	},
	adhealth.CodeNoResults: {
		"Open the page the ad leads to on your phone and time it. It should show within 3 seconds.",
		"Send the form yourself once and check that the lead arrives in MarketFlow.",
		"In MarketFlow open Settings, Ads set-up and check that leads are reported to this platform.",
	},
}

var strengthSteps = []string{
	"Open the asset groups with the button below and press Edit on the group.",
	"Fill it to 11 headlines, 2 long headlines, 4 descriptions, 4 wide, 4 square and 2 tall pictures and a logo.",
	"Add your own videos of 10 seconds or more in wide, square and tall. MarketFlow adds what it can by itself every day.",
}

var adsOffSteps = []string{
	"Open the campaign's ads with the button below.",
	"On the Ad sets tab switch on the ad set, then on the Ads tab switch on the ad.",
	"Press Review and publish if Ads Manager shows it. Money is spent from then on.",
}

// policySteps is how a policy decision of Google is read, corrected or appealed (Google Ads help
// 14107416 and 9338593, read 2027-01-01).
func policySteps(page, one string) []string {
	return []string{
		"Open the " + page + " with the button below and point at the word in the Status column: Google shows its reason.",
		"To follow it, edit the " + one + ", make all changes in one go and save. Google checks it again, usually within two working days, and shows it again after that.",
		"Is Google wrong? Open Tools, Troubleshooting, Policy manager and press Appeal beside it. An ad can be appealed 3 times, a day apart.",
	}
}

// guide gives a fix its steps, and turns its link into the button below them.
func guide(f Fix) Fix {
	if len(f.Steps) == 0 {
		f.Steps = fixSteps[f.Code]
	}
	if len(f.Steps) > 0 && f.Link != "" && len(f.Links) == 0 {
		f.Links = []adsmanager.RemedyLink{{Label: f.LinkLabel, URL: f.Link}}
		f.Link, f.LinkLabel = "", ""
	}
	return f
}
