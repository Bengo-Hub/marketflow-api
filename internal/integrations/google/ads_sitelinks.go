package google

import (
	"context"
	"slices"
	"strings"
)

// Sitelinks and callouts of running campaigns, whoever made them. Google's rules (Google Ads help
// 2375416 and policy 1054210, read 2026-12-28): a sitelink opens the domain the ad itself opens,
// its text is at most 25 characters and never repeated, at least 2 are needed for any to show, and
// Google advises 6 or more with both description lines (35 characters each).

// Text limits of a sitelink and a callout.
const (
	MaxSitelinkText = 25
	MaxSitelinkLine = 35
	MaxCalloutText  = 25
)

// LinkCampaign is a running Search or Performance Max campaign: the pages its ads open, and the
// sitelinks and callouts it shows (its own and the account's).
type LinkCampaign struct {
	ID, Name  string
	FinalURLs []string
	Sitelinks []Sitelink
	Callouts  []string
}

// LinkCampaigns reads the running campaigns; nothing is written.
func (a Ads) LinkCampaigns(ctx context.Context, customerID string) ([]LinkCampaign, error) {
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign.name, campaign.status, campaign.advertising_channel_type FROM campaign "+
		"WHERE campaign.status = 'ENABLED' AND campaign.advertising_channel_type IN ('PERFORMANCE_MAX','SEARCH') ORDER BY campaign.id LIMIT 100")
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make([]LinkCampaign, 0, len(rows))
	at := map[string]int{}
	for _, r := range rows {
		c := obj(r, "campaign")
		at[idText(c["id"])] = len(out)
		out = append(out, LinkCampaign{ID: idText(c["id"]), Name: text(c, "name")})
	}
	pages := func(r map[string]any, urls []string) {
		i, ok := at[idText(obj(r, "campaign")["id"])]
		for _, u := range urls {
			if ok && !contains(out[i].FinalURLs, u) {
				out[i].FinalURLs = append(out[i].FinalURLs, u)
			}
		}
	}
	rows, err = a.search(ctx, customerID, "SELECT campaign.id, campaign.status, asset_group.status, asset_group.final_urls FROM asset_group "+
		"WHERE campaign.status = 'ENABLED' AND asset_group.status = 'ENABLED' LIMIT 500")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		pages(r, urlsOf(obj(r, "assetGroup")["finalUrls"]))
	}
	rows, err = a.search(ctx, customerID, "SELECT campaign.id, campaign.status, campaign.advertising_channel_type, ad_group_ad.status, ad_group_ad.ad.final_urls FROM ad_group_ad "+
		"WHERE campaign.status = 'ENABLED' AND campaign.advertising_channel_type = 'SEARCH' AND ad_group_ad.status = 'ENABLED' LIMIT 500")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		pages(r, urlsOf(obj(obj(r, "adGroupAd"), "ad")["finalUrls"]))
	}
	// A text on the campaign and on the account again is shown once, so it counts once.
	add := func(c *LinkCampaign, field string, as map[string]any) {
		switch field {
		case "SITELINK":
			l := Sitelink{Text: text(obj(as, "sitelinkAsset"), "linkText")}
			if urls := urlsOf(as["finalUrls"]); len(urls) > 0 {
				l.URL = urls[0]
			}
			if !slices.ContainsFunc(c.Sitelinks, func(x Sitelink) bool { return strings.EqualFold(x.Text, l.Text) }) {
				c.Sitelinks = append(c.Sitelinks, l)
			}
		case "CALLOUT":
			if t := text(obj(as, "calloutAsset"), "calloutText"); !contains(c.Callouts, t) {
				c.Callouts = append(c.Callouts, t)
			}
		}
	}
	rows, err = a.search(ctx, customerID, "SELECT campaign.id, campaign.status, campaign_asset.field_type, campaign_asset.status, asset.final_urls, "+
		"asset.sitelink_asset.link_text, asset.callout_asset.callout_text FROM campaign_asset "+
		"WHERE campaign.status = 'ENABLED' AND campaign_asset.status = 'ENABLED' AND campaign_asset.field_type IN ('SITELINK','CALLOUT') LIMIT 2000")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if i, ok := at[idText(obj(r, "campaign")["id"])]; ok {
			add(&out[i], text(obj(r, "campaignAsset"), "fieldType"), obj(r, "asset"))
		}
	}
	rows, err = a.search(ctx, customerID, "SELECT customer_asset.field_type, customer_asset.status, asset.final_urls, "+
		"asset.sitelink_asset.link_text, asset.callout_asset.callout_text FROM customer_asset "+
		"WHERE customer_asset.status = 'ENABLED' AND customer_asset.field_type IN ('SITELINK','CALLOUT') LIMIT 500")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		for i := range out {
			add(&out[i], text(obj(r, "customerAsset"), "fieldType"), obj(r, "asset"))
		}
	}
	return out, nil
}

// AddSitelinks creates the links and adds them to the campaign; it returns the campaign asset
// links, for Undo.
func (a Ads) AddSitelinks(ctx context.Context, customerID, campaignID string, links []Sitelink) ([]string, error) {
	list := make([]campaignAsset, 0, len(links))
	for _, l := range links {
		list = append(list, campaignAsset{"SITELINK", l.asset()})
	}
	return a.addCampaignAssets(ctx, customerID, campaignID, list)
}

// AddCallouts creates the callouts and adds them to the campaign; it returns the campaign asset
// links, for Undo.
func (a Ads) AddCallouts(ctx context.Context, customerID, campaignID string, texts []string) ([]string, error) {
	list := make([]campaignAsset, 0, len(texts))
	for _, s := range texts {
		list = append(list, campaignAsset{"CALLOUT", map[string]any{"calloutAsset": map[string]any{"calloutText": s}}})
	}
	return a.addCampaignAssets(ctx, customerID, campaignID, list)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}
