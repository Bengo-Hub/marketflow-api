package google

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// What a campaign shows beside its asset groups, and what Google made on its own (owner,
// 2026-12-28: the campaign page showed 0 for everything Google made, and no sitelink or form).
// Google keeps its own pictures and texts on the asset group, but it also makes assets that only
// the account's library lists (asset.source, v26 field reference, read 2026-12-28).

// Extra is one asset on the campaign itself or on the whole account.
type Extra struct {
	Kind   string `json:"kind"` // sitelink, callout or lead_form
	Text   string `json:"text"`
	URL    string `json:"url,omitempty"`
	Source string `json:"source"` // ours or google
	// Account marks one that every campaign of the account shows.
	Account bool `json:"account,omitempty"`
}

var extraKinds = map[string]string{"SITELINK": "sitelink", "CALLOUT": "callout", "LEAD_FORM": "lead_form"}

const extraFields = "asset.name, asset.final_urls, asset.sitelink_asset.link_text, asset.callout_asset.callout_text, asset.lead_form_asset.headline"

func extraOf(link, asset map[string]any) (Extra, bool) {
	e := Extra{Kind: extraKinds[text(link, "fieldType")], Source: SourceOurs}
	switch e.Kind {
	case "sitelink":
		e.Text = text(obj(asset, "sitelinkAsset"), "linkText")
	case "callout":
		e.Text = text(obj(asset, "calloutAsset"), "calloutText")
	case "lead_form":
		if e.Text = text(asset, "name"); e.Text == "" {
			e.Text = text(obj(asset, "leadFormAsset"), "headline")
		}
	default:
		return e, false
	}
	if urls := urlsOf(asset["finalUrls"]); len(urls) > 0 {
		e.URL = urls[0]
	}
	if text(link, "source") == "AUTOMATICALLY_CREATED" {
		e.Source = SourceGoogle
	}
	return e, true
}

// CampaignExtras lists the sitelinks, callouts and lead forms a campaign shows, its own and the
// account's; nothing is written.
func (a Ads) CampaignExtras(ctx context.Context, customerID, campaignID string) ([]Extra, error) {
	if !digitsOnly.MatchString(campaignID) {
		return nil, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	out := []Extra{}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign_asset.field_type, campaign_asset.source, campaign_asset.status, "+extraFields+
		" FROM campaign_asset WHERE campaign.id = "+campaignID+" AND campaign_asset.status = 'ENABLED' AND campaign_asset.field_type IN ('SITELINK','CALLOUT','LEAD_FORM') LIMIT 200")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if e, ok := extraOf(obj(r, "campaignAsset"), obj(r, "asset")); ok {
			out = append(out, e)
		}
	}
	rows, err = a.search(ctx, customerID, "SELECT customer_asset.field_type, customer_asset.source, customer_asset.status, "+extraFields+
		" FROM customer_asset WHERE customer_asset.status = 'ENABLED' AND customer_asset.field_type IN ('SITELINK','CALLOUT','LEAD_FORM') LIMIT 200")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		e, ok := extraOf(obj(r, "customerAsset"), obj(r, "asset"))
		// The same text on the campaign and on the account is one link or callout under the ad.
		if !ok || slices.ContainsFunc(out, func(x Extra) bool { return x.Kind == e.Kind && e.Text != "" && strings.EqualFold(x.Text, e.Text) }) {
			continue
		}
		e.Account = true
		out = append(out, e)
	}
	return out, nil
}

// AutomaticAssets lists what Google made in the account's library, in use or not. Google names no
// campaign on them.
func (a Ads) AutomaticAssets(ctx context.Context, customerID string) ([]AssetRow, error) {
	rows, err := a.search(ctx, customerID, "SELECT asset.id, asset.type, asset.source, asset.text_asset.text, asset.image_asset.full_size.url, "+
		"asset.image_asset.full_size.width_pixels, asset.image_asset.full_size.height_pixels, asset.youtube_video_asset.youtube_video_id "+
		"FROM asset WHERE asset.source = 'AUTOMATICALLY_CREATED' LIMIT 200")
	if err != nil {
		return nil, err
	}
	out := make([]AssetRow, 0, len(rows))
	for _, r := range rows {
		row := assetRowOf(r)
		row.Source = SourceGoogle
		out = append(out, row)
	}
	return out, nil
}
