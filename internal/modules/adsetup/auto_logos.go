package adsetup

import (
	"context"
	"image"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/adimage"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Logos on running Performance Max campaigns (owner, 2026-12-06: "I see no logo being synced in
// all campaigns so far"; 2026-12-28: every version and layout). Each campaign gets the business's
// profile logo, square and landscape, in the layouts the logo allows (adimage.LogoVersions), up to
// the 5 Google takes of each shape, always whole. A Forever distributor without a logo of their own
// has the Forever one (shareddefaults). With brand guidelines on Google keeps logos on the campaign,
// so they go there; otherwise on each asset group. Free, logged with Undo, once per campaign and
// shape (an undone or refused one is not tried again).

// KindLogos is the change kind of an added logo.
const KindLogos = "google_logos"

// Service config keys (platform row, tenant row over it).
const (
	KeyAutoLogos    = "ads.auto_optimise.google_logos"         // on (default) or off
	KeyLogoVersions = "ads.auto_optimise.google_logo_versions" // logos per shape, default 5, 1 to 5
)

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
	want := svcconfig.Int(ctx, o.H.DB, t.ID, KeyLogoVersions, 5, 1, 5)
	var logo image.Image // fetched once, on first need
	var fetched bool
	for camp, gs := range byCampaign {
		b, ok := brands[camp]
		if !ok {
			continue
		}
		for _, s := range logoShapes {
			first := KindLogos + ":" + camp + ":" + s.field // until 2026-12-28 one logo a shape, under this key
			key := first + ":versions"
			have := logoCount(b, gs, s.field)
			if have >= want || o.settled(ctx, a, key) || o.ownerSaidNo(ctx, a, first) {
				continue
			}
			gaveOne := o.settled(ctx, a, first)
			if have == 0 && gaveOne {
				continue // refused lately, or taken out in Google Ads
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
			c := Change{CampaignID: camp, CampaignName: gs[0].CampaignName, Kind: KindLogos, Key: key}
			versions, err := adimage.LogoVersions(logo, s.ratio, s.minW, s.minH, shareddefaults.Str(t, "brand_primary_color"))
			if err != nil {
				c.Title = "Add your " + s.word + " to \"" + c.CampaignName + "\""
				c.Status, c.Error = ChangeFailed, err.Error()
				o.log(ctx, a, c)
				continue
			}
			if gaveOne {
				versions = versions[1:] // the plain one is there already
			}
			if len(versions) == 0 {
				continue
			}
			versions = versions[:min(len(versions), want-have)]
			add := make([]google.GroupAsset, 0, len(versions))
			for _, v := range versions {
				add = append(add, google.GroupAsset{FieldType: s.field, Name: t.Name + " " + s.word + ": " + v.Name, Image: v.JPEG})
				c.Points = append(c.Points, v.Name)
			}
			c.Title = "Added your " + s.word + " to \"" + c.CampaignName + "\""
			if len(add) > 1 {
				c.Title = "Added " + countOf(len(add), "version") + " of your " + s.word + " to \"" + c.CampaignName + "\""
			}
			if b.Guidelines {
				links, err := ads.AddCampaignImages(ctx, a.ExternalID, camp, add)
				if err != nil {
					c.Status, c.Error = ChangeFailed, safeErr(err)
				} else {
					c.Status, c.Undo = ChangeApplied, map[string]any{"campaign_assets": links}
				}
			} else {
				var all []string
				var lastErr error
				for _, g := range gs {
					room := want - g.Count[s.field]
					if room <= 0 {
						continue
					}
					links, err := ads.AddGroupAssetsLinked(ctx, a.ExternalID, g.ID, add[:min(room, len(add))])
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

// logoCount is how many logos of this field the campaign shows: its own, plus, without brand
// guidelines, those of its asset group with the fewest.
func logoCount(b google.CampaignBrand, gs []google.AssetGroup, field string) int {
	n := 0
	for _, x := range b.Assets {
		if x.FieldType == field {
			n++
		}
	}
	if b.Guidelines {
		return n
	}
	low := -1
	for _, g := range gs {
		if c := g.Count[field]; low < 0 || c < low {
			low = c
		}
	}
	return n + max(low, 0)
}
