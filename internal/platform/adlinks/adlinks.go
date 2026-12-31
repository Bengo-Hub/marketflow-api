// Package adlinks builds links that open the exact page of an ad platform for a manual step
// (owner, 2026-11-30): the right Google Ads account, campaign or asset group, the right Meta ad
// account and campaign, the right TikTok advertiser.
//
// Google Ads picks the account from the "__e" parameter (the customer id without dashes), for
// example https://ads.google.com/aw/assetgroup/edit?campaignId=1&assetgroupId=2&__e=2018958413.
// Without it Google opens the account the person used last, which is the wrong one for an agency
// or a person with several accounts.
package adlinks

import (
	"net/url"
	"strings"
)

// GoogleBase is the Google Ads web app.
const GoogleBase = "https://ads.google.com/aw/"

// digits keeps the digits of an id ("201-895-8413" to "2018958413"); anything else gives "".
func digits(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if s == "" || len(s) > 20 {
		return ""
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return s
}

// Google is a Google Ads page (path such as "campaigns/settings") for one account, with optional
// id parameters in pairs ("campaignId", "123"). An id that is not digits is left out, so a bad
// value never ends up in the link; a customer id that is not digits leaves __e out.
func Google(path, customerID string, params ...string) string {
	q := []string{}
	for i := 0; i+1 < len(params); i += 2 {
		if v := digits(params[i+1]); v != "" {
			q = append(q, url.QueryEscape(params[i])+"="+v)
		}
	}
	if c := digits(customerID); c != "" {
		q = append(q, "__e="+c)
	}
	u := GoogleBase + strings.Trim(path, "/")
	if len(q) > 0 {
		u += "?" + strings.Join(q, "&")
	}
	return u
}

// WithAccount adds __e to a Google Ads link that has none (an admin-configured page link).
func WithAccount(link, customerID string) string {
	c := digits(customerID)
	if c == "" || !strings.HasPrefix(link, GoogleBase) || strings.Contains(link, "__e=") {
		return link
	}
	sep := "?"
	if strings.Contains(link, "?") {
		sep = "&"
	}
	return link + sep + "__e=" + c
}

// GoogleCampaign is a campaign's overview.
func GoogleCampaign(customerID, campaignID string) string {
	return Google("overview", customerID, "campaignId", campaignID)
}

// GoogleCampaignSettings is a campaign's settings (bidding, goals, Final URL expansion under
// Additional settings, customer acquisition).
func GoogleCampaignSettings(customerID, campaignID string) string {
	return Google("campaigns/settings", customerID, "campaignId", campaignID)
}

// GoogleAssetGroups lists a Performance Max campaign's asset groups (New asset group is there).
func GoogleAssetGroups(customerID, campaignID string) string {
	return Google("assetgroups", customerID, "campaignId", campaignID)
}

// GoogleAssetGroup is one asset group's editor (Final URL, texts, pictures, videos).
func GoogleAssetGroup(customerID, campaignID, groupID string) string {
	return Google("assetgroup/edit", customerID, "campaignId", campaignID, "assetgroupId", groupID)
}

// GoogleCampaignAssets is a campaign's assets (sitelinks, callouts, lead form).
func GoogleCampaignAssets(customerID, campaignID string) string {
	return Google("assetreport/associations", customerID, "campaignId", campaignID)
}

// GoogleConversions is the account's conversion summary.
func GoogleConversions(customerID string) string { return Google("conversions", customerID) }

// GoogleRecommendations is the account's (or a campaign's) recommendations page.
func GoogleRecommendations(customerID, campaignID string) string {
	return Google("recommendations", customerID, "campaignId", campaignID)
}

// MetaCampaign is a campaign in Meta Ads Manager ("act_" is optional on the ad account id).
func MetaCampaign(adAccountID, campaignID string) string {
	act := digits(strings.TrimPrefix(strings.TrimSpace(adAccountID), "act_"))
	u := "https://adsmanager.facebook.com/adsmanager/manage/campaigns"
	q := []string{}
	if act != "" {
		q = append(q, "act="+act)
	}
	if id := digits(campaignID); id != "" {
		q = append(q, "selected_campaign_ids="+id)
	}
	if len(q) > 0 {
		u += "?" + strings.Join(q, "&")
	}
	return u
}

// MetaAds lists the ads of one campaign in Meta Ads Manager.
func MetaAds(adAccountID, campaignID string) string {
	return strings.Replace(MetaCampaign(adAccountID, campaignID), "/manage/campaigns", "/manage/ads", 1)
}

// MetaEdit opens an ad set (or, without one, its campaign) for editing in Meta Ads Manager. Facebook
// shows some of its messages only there. Without either it is the ad account's campaigns.
func MetaEdit(adAccountID, campaignID, adSetID string) string {
	u := MetaCampaign(adAccountID, campaignID)
	if digits(campaignID) == "" {
		return u
	}
	if id := digits(adSetID); id != "" {
		return strings.Replace(u, "/manage/campaigns?", "/manage/adsets/edit?", 1) + "&selected_adset_ids=" + id
	}
	return strings.Replace(u, "/manage/campaigns?", "/manage/campaigns/edit?", 1)
}

// TikTokCampaign is a campaign in TikTok Ads Manager for one advertiser.
func TikTokCampaign(advertiserID, campaignID string) string {
	u := "https://ads.tiktok.com/i18n/perf/campaign"
	q := []string{}
	if a := digits(advertiserID); a != "" {
		q = append(q, "aadvid="+a)
	}
	if id := digits(campaignID); id != "" {
		q = append(q, "keyword="+id)
	}
	if len(q) > 0 {
		u += "?" + strings.Join(q, "&")
	}
	return u
}
