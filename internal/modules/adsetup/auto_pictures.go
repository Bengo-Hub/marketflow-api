package adsetup

import (
	"context"
	"fmt"
	"strconv"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/adimage"
)

// fillPictures adds the business's pictures to one asset group in Google-first mode with every
// picture on (owner, 2026-12-07: send all pictures, people included, so Google makes the rest).
// One change per shape and batch, with Undo, at most maxPictures a shape a run and within
// Google's limit; a picture the group already has (its name says so) or one too small for the
// shape is left out. Outside that mode pictures stay the owner's choice in the setup assistant.
func (o *AutoOptimiser) fillPictures(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, g google.AssetGroup, pics []Picture) {
	for _, k := range materialKinds {
		if k.Ratio <= 0 {
			continue
		}
		room := k.Max - g.Count[k.Field]
		key := KindGroupAssets + ":" + g.ID + ":" + k.Field + ":" + strconv.Itoa(g.Count[k.Field])
		if room <= 0 || o.settled(ctx, a, key) {
			continue
		}
		var add []google.GroupAsset
		var media []Media
		for _, p := range pics {
			if len(add) == min(room, maxPictures) {
				break
			}
			if g.Names[pictureName(k, p)] {
				continue
			}
			if p.Width > 0 && p.Height > 0 {
				if w, h := adimage.Cut(p.Width, p.Height, k.Ratio); w < k.MinW || h < k.MinH {
					continue
				}
			}
			if p.load == nil {
				continue
			}
			img, err := p.load(ctx)
			if err != nil {
				continue
			}
			b, err := adimage.CropJPEG(img, k.Ratio, k.MinW, k.MinH)
			if err != nil {
				continue
			}
			add = append(add, google.GroupAsset{FieldType: k.Field, Name: pictureName(k, p), Image: b})
			media = append(media, Media{URL: p.URL})
		}
		if len(add) == 0 {
			continue
		}
		name := k.Name + "s"
		if len(add) == 1 {
			name = k.Name
		}
		c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindGroupAssets, Key: key, Media: media,
			Title:  fmt.Sprintf("Added %d %s to the ad group \"%s\"", len(add), name, g.Name),
			Points: []string{"Google-first mode sends all your pictures, people in them included. You can switch that off in Settings."}}
		links, err := ads.AddGroupAssetsLinked(ctx, a.ExternalID, g.ID, add)
		if err != nil {
			c.Status, c.Error = ChangeFailed, safeErr(err)
		} else {
			c.Status, c.Undo = ChangeApplied, map[string]any{"asset_group_assets": links}
			for _, x := range add {
				g.Names[x.Name] = true
			}
		}
		o.log(ctx, a, c)
	}
}
