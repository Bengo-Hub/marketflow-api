package google

import (
	"context"
	"fmt"
)

// CampaignLinks is where a Performance Max campaign keeps its links, read only: the asset
// groups' final URLs, every asset of the groups that has final URLs of its own, and the
// campaign's final URL suffix and URL expansion opt-out. It answers where an ad's link sits when
// an asset group made in Google Ads shows none.
type CampaignLinks struct {
	FinalURLSuffix     string       `json:"final_url_suffix"`
	URLExpansionOptOut *bool        `json:"url_expansion_opt_out,omitempty"`
	Groups             []GroupLinks `json:"groups"`
	Assets             []AssetLinks `json:"assets"`
}

// GroupLinks is one asset group's final URLs.
type GroupLinks struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	FinalURLs []string `json:"final_urls"`
}

// AssetLinks is one asset of a group with its own final URLs.
type AssetLinks struct {
	GroupID   string   `json:"group_id"`
	FieldType string   `json:"field_type"`
	AssetID   string   `json:"asset_id"`
	AssetType string   `json:"asset_type"`
	FinalURLs []string `json:"final_urls"`
}

// CampaignLinks reads the campaign's links in three searches; nothing is written.
func (a Ads) CampaignLinks(ctx context.Context, customerID, campaignID string) (CampaignLinks, error) {
	out := CampaignLinks{Groups: []GroupLinks{}, Assets: []AssetLinks{}}
	if !digitsOnly.MatchString(campaignID) {
		return out, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign.final_url_suffix, campaign.url_expansion_opt_out FROM campaign WHERE campaign.id = "+campaignID)
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		c := obj(r, "campaign")
		out.FinalURLSuffix = text(c, "finalUrlSuffix")
		if b, ok := c["urlExpansionOptOut"].(bool); ok {
			out.URLExpansionOptOut = &b
		}
	}
	rows, err = a.search(ctx, customerID, "SELECT asset_group.id, asset_group.name, asset_group.final_urls FROM asset_group "+
		"WHERE campaign.id = "+campaignID+" AND asset_group.status != 'REMOVED' LIMIT 50")
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		g := obj(r, "assetGroup")
		out.Groups = append(out.Groups, GroupLinks{ID: idText(g["id"]), Name: text(g, "name"), FinalURLs: urlsOf(g["finalUrls"])})
	}
	rows, err = a.search(ctx, customerID, "SELECT asset_group.id, asset_group_asset.field_type, asset.id, asset.type, asset.final_urls "+
		"FROM asset_group_asset WHERE campaign.id = "+campaignID+" AND asset_group_asset.status != 'REMOVED' LIMIT 500")
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		as := obj(r, "asset")
		urls := urlsOf(as["finalUrls"])
		if len(urls) == 0 {
			continue
		}
		out.Assets = append(out.Assets, AssetLinks{GroupID: idText(obj(r, "assetGroup")["id"]), FieldType: text(obj(r, "assetGroupAsset"), "fieldType"),
			AssetID: idText(as["id"]), AssetType: text(as, "type"), FinalURLs: urls})
	}
	return out, nil
}

// urlsOf reads a JSON list of links.
func urlsOf(v any) []string {
	out := []string{}
	list, _ := v.([]any)
	for _, u := range list {
		if s, ok := u.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// SetupAssets is what one campaign's setup list reads besides its links: how many logos it has
// (its own and its asset groups') and every sitelink it shows (its own and the account's).
type SetupAssets struct {
	Logos     int      `json:"logos"`
	Sitelinks []string `json:"sitelinks"`
}

// CampaignSetupAssets reads the campaign's logos and sitelinks; nothing is written.
func (a Ads) CampaignSetupAssets(ctx context.Context, customerID, campaignID string) (SetupAssets, error) {
	out := SetupAssets{Sitelinks: []string{}}
	if !digitsOnly.MatchString(campaignID) {
		return out, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	for _, q := range []string{
		"SELECT asset_group_asset.field_type FROM asset_group_asset WHERE campaign.id = " + campaignID +
			" AND asset_group_asset.field_type IN ('LOGO','LANDSCAPE_LOGO') AND asset_group_asset.status != 'REMOVED' LIMIT 100",
		"SELECT campaign_asset.field_type, asset.final_urls FROM campaign_asset WHERE campaign.id = " + campaignID +
			" AND campaign_asset.field_type IN ('LOGO','LANDSCAPE_LOGO','SITELINK') AND campaign_asset.status != 'REMOVED' LIMIT 200",
		"SELECT customer_asset.field_type, asset.final_urls FROM customer_asset WHERE customer_asset.field_type = 'SITELINK' AND customer_asset.status != 'REMOVED' LIMIT 200",
	} {
		rows, err := a.search(ctx, customerID, q)
		if err != nil {
			return out, err
		}
		for _, r := range rows {
			ft := text(obj(r, "assetGroupAsset"), "fieldType")
			if ft == "" {
				ft = text(obj(r, "campaignAsset"), "fieldType")
			}
			if ft == "" {
				ft = text(obj(r, "customerAsset"), "fieldType")
			}
			switch ft {
			case "LOGO", "LANDSCAPE_LOGO":
				out.Logos++
			case "SITELINK":
				out.Sitelinks = append(out.Sitelinks, urlsOf(obj(r, "asset")["finalUrls"])...)
			}
		}
	}
	return out, nil
}
