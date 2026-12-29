package adsetup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
)

// The shapes a business has no video in (owner, 2026-12-28: videos are always filled to Google's
// advice, which is a wide, a square and a tall one of 10 seconds or more in every asset group). Most
// businesses film tall only. For each shape an asset group has no video in, MarketFlow makes one copy
// of the newest approved video about the same thing: the whole video beside a panel in the brand
// colour (creative.Renderer.PanelCopy). The copy goes to Google like any other video, with Undo.

// KeyAutoVideoShapes is the service config switch of these copies: on (default) or off.
const KeyAutoVideoShapes = "ads.auto_optimise.video_shapes"

// videoShapes are the shapes Google asks for, wide first, and the format a copy is made in.
var videoShapes = []struct{ shape, format string }{{"landscape", "1920x1080"}, {"square", "1080x1080"}, {"vertical", "1080x1920"}}

// shapedVideo is a video in a shape: one Google has or gets, or one a copy can be made from.
type shapedVideo struct {
	adVideo
	shape         string
	version       uuid.UUID
	width, height int
	seconds       int
}

// videoPick is a video to queue.
type videoPick struct {
	key     string
	version uuid.UUID
	c       Change
}

// videoRecord is the record of a video on its way to Google.
func videoRecord(key string, camp google.AssetGroup, v adVideo, points ...string) Change {
	return Change{CampaignID: camp.CampaignID, CampaignName: camp.CampaignName,
		Kind: KindAdVideo, Key: key, Status: ChangeApproved, Undo: v.undo(),
		Title: "Sending your video \"" + v.Name + "\" to Google Ads",
		Points: append(points, "MarketFlow adds it to your ad groups as soon as Google has prepared it.",
			"Google keeps it as an unlisted video for your ads. It does not appear on your YouTube channel.")}
}

// campaignFor is the campaign whose open asset groups the video suits, empty when there are several
// (the record then shows on each); ok is false when it suits none.
func (v adVideo) campaignFor(t *ent.Tenant, open []google.AssetGroup) (camp google.AssetGroup, ok bool) {
	for _, g := range open {
		if !v.suits(t, g) {
			continue
		}
		if ok && g.CampaignID != camp.CampaignID {
			return google.AssetGroup{}, true
		}
		camp, ok = g, true
	}
	return camp, ok
}

// missingShapes picks the copies to make: for each open asset group and each shape it has no video in,
// one of the newest video about the same thing. have are the videos Google has or gets, bases the
// approved videos, newest first. A video the owner took out of the ads, or that Google refused, is not
// copied, and a copy is offered once.
func missingShapes(t *ent.Tenant, open []google.AssetGroup, have, bases []shapedVideo, known map[string]string) map[string][]videoPick {
	ended := map[string]bool{}
	for key, status := range known {
		if status != ChangeApproved && status != ChangeApplied {
			version, _, _ := strings.Cut(strings.TrimPrefix(key, KindAdVideo+":"), ":")
			ended[version] = true
		}
	}
	out := map[string][]videoPick{}
	for _, s := range videoShapes {
		for _, g := range open {
			covers := func(v shapedVideo) bool { return v.shape == s.shape && v.suits(t, g) }
			if slices.ContainsFunc(have, covers) {
				continue
			}
			i := slices.IndexFunc(bases, func(b shapedVideo) bool {
				return b.shape != s.shape && b.suits(t, g) && !ended[b.version.String()] && known[adVideoKey(b.version, s.shape)] == "" &&
					creative.PanelFits(b.width, b.height, s.format)
			})
			if i < 0 {
				continue
			}
			b := bases[i]
			v := b.adVideo
			v.Panel = s.format
			camp, _ := v.campaignFor(t, open)
			out[s.shape] = append(out[s.shape], videoPick{key: adVideoKey(b.version, s.shape), version: b.version, c: videoRecord(adVideoKey(b.version, s.shape), camp, v,
				fmt.Sprintf("%s video, %d seconds long, made from your %s one", shapeWords[s.shape], b.seconds, strings.ToLower(shapeWords[b.shape])),
				"Your whole video plays beside a panel in your brand colour, with your logo and your contacts.")})
			b.shape = s.shape
			have = append(have, b) // another group about the same thing gets this one
		}
	}
	return out
}

// shapeVideo makes the copy a queued record waits for and answers its file. The work runs in
// marketflow-ai, so the first turn starts it and a later one finds it done.
func (o *AutoOptimiser) shapeVideo(ctx context.Context, a *ent.ConnectedAccount, v adVideo) (string, error) {
	if o.PanelCopy == nil {
		return "", errors.New("video copies are not set up on this server")
	}
	id, err := uuid.Parse(v.AssetID)
	if err != nil {
		return "", errVideoGone
	}
	src, err := o.H.DB.CreativeAsset.Query().Where(creativeasset.IDEQ(id), creativeasset.TenantIDEQ(a.TenantID), creativeasset.PurgedAtIsNil(),
		creativeasset.HasVersionWith(creativeversion.StatusEQ("approved"))).Only(ctx)
	if ent.IsNotFound(err) {
		return "", errVideoGone
	}
	if err != nil {
		return "", err
	}
	made, err := o.PanelCopy(ctx, src, v.Panel, creative.PanelAbout{Offer: v.Offer, PhotoURL: v.Photo})
	if err != nil {
		return "", err
	}
	return made.ID.String(), nil
}
