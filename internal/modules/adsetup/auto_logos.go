package adsetup

import (
	"context"
	"image"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/adimage"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// Logos on running Performance Max campaigns (owner, 2026-12-06: "I see no logo being synced in
// all campaigns so far"). A campaign without a square logo, or without a landscape one, gets the
// business's profile logo, fitted whole (adimage.FitLogo), never cropped. With brand guidelines on
// Google keeps logos on the campaign, so they go there; otherwise on each asset group. Free, logged
// with Undo, once per campaign and shape (an undone or refused one is not tried again).

// KindLogos is the change kind of an added logo.
const KindLogos = "google_logos"

// KeyAutoLogos switches the step (on by default).
const KeyAutoLogos = "ads.auto_optimise.google_logos"

// logoShapes are Google's two logo fields: ratio, smallest size and the asset name's word.
var logoShapes = []struct {
	field      string
	ratio      float64
	minW, minH int
	word       string
}{
	{"LOGO", 1, 128, 128, "logo"},
	{"LANDSCAPE_LOGO", 4, 512, 128, "landscape logo"},
}

// logos adds the missing logos of each running campaign.
func (o *AutoOptimiser) logos(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, groups []google.AssetGroup) error {
	src := shareddefaults.Str(t, "logo_url")
	if src == "" || o.H.Fetch == nil || len(groups) == 0 {
		return nil
	}
	brands, err := ads.CampaignBrands(ctx, a.ExternalID, "")
	if err != nil {
		return err
	}
	byCampaign := map[string][]google.AssetGroup{}
	for _, g := range groups {
		byCampaign[g.CampaignID] = append(byCampaign[g.CampaignID], g)
	}
	var logo image.Image // fetched once, on first need
	var fetched bool
	for camp, gs := range byCampaign {
		b, ok := brands[camp]
		if !ok {
			continue
		}
		for _, s := range logoShapes {
			key := KindLogos + ":" + camp + ":" + s.field
			if hasLogo(b, gs, s.field) || o.settled(ctx, a, key) {
				continue
			}
			if !fetched {
				fetched = true
				if img, err := adimage.Fetch(ctx, o.H.Fetch, src); err == nil {
					logo = img
				}
			}
			if logo == nil {
				return nil // the profile logo cannot be read; the setup checklist says so
			}
			data, err := adimage.FitLogo(logo, s.ratio, s.minW, s.minH)
			c := Change{CampaignID: camp, CampaignName: gs[0].CampaignName, Kind: KindLogos, Key: key,
				Title: "Added your " + s.word + " to \"" + gs[0].CampaignName + "\"", Points: []string{"From your business profile, shown whole"}}
			if err != nil {
				c.Status, c.Error = ChangeFailed, err.Error()
				o.log(ctx, a, c)
				continue
			}
			asset := google.GroupAsset{FieldType: s.field, Name: t.Name + " " + s.word, Image: data}
			if b.Guidelines {
				links, err := ads.AddCampaignImages(ctx, a.ExternalID, camp, []google.GroupAsset{asset})
				if err != nil {
					c.Status, c.Error = ChangeFailed, safeErr(err)
				} else {
					c.Status, c.Undo = ChangeApplied, map[string]any{"campaign_assets": links}
				}
			} else {
				var all []string
				var lastErr error
				for _, g := range gs {
					if g.Count[s.field] > 0 {
						continue // this group has one already
					}
					links, err := ads.AddGroupAssetsLinked(ctx, a.ExternalID, g.ID, []google.GroupAsset{asset})
					if err != nil {
						lastErr = err
						continue
					}
					all = append(all, links...)
				}
				if len(all) == 0 && lastErr != nil {
					c.Status, c.Error = ChangeFailed, safeErr(lastErr)
				} else {
					c.Status, c.Undo = ChangeApplied, map[string]any{"asset_group_assets": all}
				}
			}
			o.log(ctx, a, c)
		}
	}
	return nil
}

// hasLogo reports a campaign that already shows a logo of this field, on the campaign or on all its groups.
func hasLogo(b google.CampaignBrand, gs []google.AssetGroup, field string) bool {
	for _, x := range b.Assets {
		if x.FieldType == field {
			return true
		}
	}
	if b.Guidelines {
		return false
	}
	for _, g := range gs {
		if g.Count[field] == 0 {
			return false
		}
	}
	return true
}
