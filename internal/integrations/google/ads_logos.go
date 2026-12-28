package google

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
)

// Logos of a Performance Max campaign. With brand guidelines on (Campaign.brand_guidelines_enabled)
// Google keeps the logos and the business name on the campaign (campaign_asset), not on the asset
// group, so a reader of asset_group_asset alone sees none.

// CampaignBrand is what a campaign itself carries for its brand.
type CampaignBrand struct {
	Guidelines bool
	Assets     []AssetRow
}

// CampaignBrands reads the brand of one campaign, or of every running Performance Max campaign with "".
func (a Ads) CampaignBrands(ctx context.Context, customerID, campaignID string) (map[string]CampaignBrand, error) {
	where := "campaign.status = 'ENABLED'"
	if campaignID != "" {
		if !digitsOnly.MatchString(campaignID) {
			return nil, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
		}
		where = "campaign.id = " + campaignID
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign.brand_guidelines_enabled FROM campaign WHERE "+where+
		" AND campaign.advertising_channel_type = 'PERFORMANCE_MAX' LIMIT 100")
	if err != nil {
		return nil, err
	}
	out := make(map[string]CampaignBrand, len(rows))
	for _, r := range rows {
		c := obj(r, "campaign")
		on, _ := c["brandGuidelinesEnabled"].(bool)
		out[idText(c["id"])] = CampaignBrand{Guidelines: on}
	}
	if len(out) == 0 {
		return out, nil
	}
	rows, err = a.search(ctx, customerID, "SELECT campaign.id, campaign_asset.field_type, campaign_asset.source, campaign_asset.status, asset.id, asset.type, "+
		"asset.image_asset.full_size.url, asset.image_asset.full_size.width_pixels, asset.image_asset.full_size.height_pixels FROM campaign_asset WHERE "+where+
		" AND campaign_asset.field_type IN ('LOGO','LANDSCAPE_LOGO') AND campaign_asset.status != 'REMOVED' LIMIT 500")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		id := idText(obj(r, "campaign")["id"])
		b, ok := out[id]
		if !ok {
			continue
		}
		l, as := obj(r, "campaignAsset"), obj(r, "asset")
		full := obj(obj(as, "imageAsset"), "fullSize")
		row := AssetRow{CampaignID: id, ID: idText(as["id"]), FieldType: text(l, "fieldType"), Source: SourceOurs, Type: text(as, "type"),
			ImageURL: text(full, "url"), Width: int64Of(full["widthPixels"]), Height: int64Of(full["heightPixels"]), Status: text(l, "status")}
		if text(l, "source") == "AUTOMATICALLY_CREATED" {
			row.Source = SourceGoogle
		}
		b.Assets = append(b.Assets, row)
		out[id] = b
	}
	return out, nil
}

// AddCampaignImages creates pictures and links them to the campaign, all or nothing; it returns the
// campaign asset links, for Undo.
func (a Ads) AddCampaignImages(ctx context.Context, customerID, campaignID string, add []GroupAsset) ([]string, error) {
	list := make([]campaignAsset, 0, len(add))
	for _, x := range add {
		list = append(list, campaignAsset{x.FieldType, map[string]any{"name": x.Name, "type": "IMAGE", "imageAsset": map[string]any{"data": x.Image}}})
	}
	return a.addCampaignAssets(ctx, customerID, campaignID, list)
}

// campaignAsset is an asset to create and the place on the campaign it is linked to.
type campaignAsset struct {
	FieldType string
	Create    map[string]any
}

// addCampaignAssets creates the assets and links them to the campaign, all or nothing; it returns
// the campaign asset links.
func (a Ads) addCampaignAssets(ctx context.Context, customerID, campaignID string, add []campaignAsset) ([]string, error) {
	if !digitsOnly.MatchString(campaignID) || len(add) == 0 {
		return nil, fmt.Errorf("google ads: assets need a campaign")
	}
	cid := CustomerDigits(customerID)
	var assets, links []map[string]any
	for i, x := range add {
		rn := "customers/" + cid + "/assets/" + strconv.Itoa(-1-i)
		x.Create["resourceName"] = rn
		assets = append(assets, map[string]any{"assetOperation": map[string]any{"create": x.Create}})
		links = append(links, map[string]any{"campaignAssetOperation": map[string]any{"create": map[string]any{
			"campaign": "customers/" + cid + "/campaigns/" + campaignID, "asset": rn, "fieldType": x.FieldType}}})
	}
	var out struct {
		Responses []struct {
			Link *struct {
				ResourceName string `json:"resourceName"`
			} `json:"campaignAssetResult"`
		} `json:"mutateOperationResponses"`
	}
	if err := a.do(ctx, http.MethodPost, "/customers/"+cid+"/googleAds:mutate", map[string]any{"mutateOperations": append(assets, links...)}, &out); err != nil {
		return nil, err
	}
	var names []string
	for _, r := range out.Responses {
		if r.Link != nil && r.Link.ResourceName != "" {
			names = append(names, r.Link.ResourceName)
		}
	}
	return names, nil
}
