package adsmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Dynamic creative (owner, 2026-12-08): one website boost mixes the ad's hooks and videos in a
// single Meta dynamic creative ad, and the worker reads back which hook and video won. Meta's docs
// (read 2026-12-08, see meta/dynamic_creative.go) require OFFSITE_CONVERSIONS for traffic, leads,
// engagement and sales, so I run it only for OUTCOME_TRAFFIC boosts of a business with a Meta
// pixel; the WhatsApp and instant form boosts keep their extras (an instant form is not in the
// documented asset feed). It is a plan feature, and the platform switch starts off.
const (
	// FeatureDynamicCreative is the plan feature (subscriptions-api, Growth and up).
	FeatureDynamicCreative = "marketflow_dynamic_creative"
	// KeyDynamicCreative is the switch (service_config, tenant over platform): only "on" turns it on.
	KeyDynamicCreative = "ads.meta.dynamic_creative"
	// KeyDynamicEvent is the pixel event the dynamic ad set optimises for; DefaultDynamicEvent when unset.
	KeyDynamicEvent     = "ads.meta.dynamic_creative_event"
	DefaultDynamicEvent = "LEAD"
	// MaxDynamicHooks are the hook variants added to the boost's own text (Meta takes 5 bodies).
	MaxDynamicHooks = meta.MaxFeedTexts - 1
	// DynamicReadEvery is how often the worker reads the per-asset results of a live dynamic boost.
	DynamicReadEvery = 6 * time.Hour
)

// DynamicState is a dynamic boost's assets as sent to Meta, so the per-asset results map back to
// the hooks and the Studio videos, and the last results read.
type DynamicState struct {
	Bodies  []DynamicBody   `json:"bodies,omitempty"`
	Videos  []DynamicVideo  `json:"videos,omitempty"`
	Results *DynamicResults `json:"results,omitempty"`
}

// DynamicBody is one ad text of the feed; Hook is the hook it opens on, empty for the boost's own text.
type DynamicBody struct {
	Hook string `json:"hook,omitempty"`
	Text string `json:"text"`
}

// DynamicVideo is one video of the feed: the Studio asset and Meta's video id.
type DynamicVideo struct {
	AssetID string `json:"asset_id,omitempty"`
	VideoID string `json:"meta_video_id"`
}

// AssetResult is one asset's lifetime numbers in the dynamic ad.
type AssetResult struct {
	MetaAssetID string  `json:"meta_asset_id,omitempty"`
	Text        string  `json:"text,omitempty"`
	Hook        string  `json:"hook,omitempty"`
	AssetID     string  `json:"asset_id,omitempty"` // the Studio video
	VideoID     string  `json:"meta_video_id,omitempty"`
	Impressions int64   `json:"impressions"`
	Clicks      int64   `json:"clicks"`
	Results     int64   `json:"results"`
	Spend       float64 `json:"spend"`
	Currency    string  `json:"currency,omitempty"`
}

// DynamicResults are the per-asset results, the winners first in their lists.
type DynamicResults struct {
	TopBody  *AssetResult  `json:"top_body,omitempty"`
	TopVideo *AssetResult  `json:"top_video,omitempty"`
	Bodies   []AssetResult `json:"bodies,omitempty"`
	Videos   []AssetResult `json:"videos,omitempty"`
	ReadAt   time.Time     `json:"read_at"`
}

// MinAssetImpressions is the fewest impressions an asset needs before it can be called the winner.
const MinAssetImpressions = 1000

// dynamicOn reports whether a plan runs as one dynamic creative ad: asked for, a website boost
// with a pixel and an https link, and something to test (a second video or a hook).
func dynamicOn(p Plan) bool {
	return p.Dynamic && p.Objective == "OUTCOME_TRAFFIC" && p.PixelID != "" && strings.HasPrefix(p.Link, "https://") &&
		(len(p.Extras) > 0 || len(p.Hooks) > 0)
}

// dynamicBodies are the ad texts: the boost's own text first, then each hook leading it, each
// within Meta's body length and never twice.
func dynamicBodies(p Plan) []DynamicBody {
	msg := strings.TrimSpace(p.Message)
	out := []DynamicBody{{Text: msg}}
	seen := map[string]bool{plainText(msg): true}
	for _, h := range p.Hooks {
		h = strings.TrimSpace(h)
		if h == "" || strings.HasPrefix(plainText(msg), plainText(h)) {
			continue
		}
		text := h + "\n\n" + msg
		if utf8.RuneCountInString(text) > meta.MaxFeedBodyRunes || seen[plainText(text)] {
			continue
		}
		seen[plainText(text)] = true
		out = append(out, DynamicBody{Hook: h, Text: text})
		if len(out) == meta.MaxFeedTexts {
			break
		}
	}
	return out
}

func plainText(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// dynamicTitles are the headline and any extra's own headline.
func dynamicTitles(p Plan) []string {
	out := []string{p.Headline}
	for _, v := range p.Extras {
		out = append(out, v.Headline)
	}
	return meta.FeedTexts(out, meta.MaxFeedTitleRunes, meta.MaxFeedTexts)
}

var hookVoiceTag = regexp.MustCompile(`\[[^\]]*\]`)

// VersionHooks are the hook variants marketflow-ai wrote for a video ad (copy.script.hooks, then
// the scored hooks in metadata.hook_scores, the chosen one first), without voice tags, at most
// MaxDynamicHooks and never twice.
func VersionHooks(v *ent.CreativeVersion) []string {
	if v == nil {
		return nil
	}
	var list []string
	if scores, ok := v.Metadata["hook_scores"].([]any); ok {
		for _, e := range scores {
			if m, _ := e.(map[string]any); m != nil && m["chosen"] == true {
				h, _ := m["hook"].(string)
				list = append(list, h)
			}
		}
	}
	if script, ok := v.Copy["script"].(map[string]any); ok {
		hs, _ := script["hooks"].([]any)
		for _, e := range hs {
			h, _ := e.(string)
			list = append(list, h)
		}
	}
	if scores, ok := v.Metadata["hook_scores"].([]any); ok {
		for _, e := range scores {
			if m, _ := e.(map[string]any); m != nil {
				h, _ := m["hook"].(string)
				list = append(list, h)
			}
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range list {
		h = strings.Join(strings.Fields(hookVoiceTag.ReplaceAllString(h, " ")), " ")
		if h == "" || seen[strings.ToLower(h)] {
			continue
		}
		seen[strings.ToLower(h)] = true
		out = append(out, h)
		if len(out) == MaxDynamicHooks {
			break
		}
	}
	return out
}

// DynamicSwitchOn is the platform switch (tenant over platform), off unless "on".
func DynamicSwitchOn(ctx context.Context, db *ent.Client, tid uuid.UUID) bool {
	return strings.EqualFold(svcconfig.Value(ctx, db, tid, KeyDynamicCreative), "on")
}

// DynamicEvent is the pixel event a dynamic ad set optimises for.
func DynamicEvent(ctx context.Context, db *ent.Client, tid uuid.UUID) string {
	if v := strings.ToUpper(svcconfig.Value(ctx, db, tid, KeyDynamicEvent)); v != "" {
		return v
	}
	return DefaultDynamicEvent
}

// TenantPixel is the business's Meta pixel, as the ads setup assistant saved it for the
// Conversions API (provider settings meta_ads/capi pixel_id); "" when none.
func TenantPixel(ctx context.Context, db *ent.Client, tid uuid.UUID) string {
	row, err := db.ProviderSetting.Query().Where(providersetting.TenantIDEQ(tid.String()), providersetting.ProviderTypeEQ("meta_ads"),
		providersetting.ProviderNameEQ("capi"), providersetting.KeyEQ("pixel_id"), providersetting.IsActiveEQ(true)).First(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(row.Value)
}

// IsDynamicBoost reports whether a campaign is a boost launched as a dynamic creative ad, which
// Meta does not let anyone delete or archive.
func IsDynamicBoost(c *ent.Campaign) bool {
	st, ok := launchStateOf(c)
	return ok && st.Dynamic != nil
}

func launchStateOf(c *ent.Campaign) (State, bool) {
	raw, ok := c.Metadata["launch"]
	if !ok {
		return State{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return State{}, false
	}
	var l stored
	if json.Unmarshal(b, &l) != nil {
		return State{}, false
	}
	return l.State, true
}

// PickDynamicResults turns Meta's per-asset rows into the stored results: each body mapped to its
// hook, each video to its Studio asset, best first. The best is the one with results at the lowest
// cost, else the best click rate; only an asset with MinAssetImpressions can be the top one.
func PickDynamicResults(bodies, videos []meta.AssetRow, ds DynamicState, now time.Time) DynamicResults {
	hookOf := map[string]string{}
	for _, b := range ds.Bodies {
		hookOf[plainText(b.Text)] = b.Hook
	}
	assetOf := map[string]string{}
	for _, v := range ds.Videos {
		assetOf[v.VideoID] = v.AssetID
	}
	conv := func(r meta.AssetRow) AssetResult {
		leads, talks := r.Results()
		return AssetResult{MetaAssetID: r.AssetID, Impressions: parseCount(r.Impressions), Clicks: parseCount(r.Clicks),
			Results: leads + talks, Spend: parseMoney(r.Spend), Currency: r.Currency}
	}
	res := DynamicResults{ReadAt: now.UTC()}
	for _, r := range bodies {
		a := conv(r)
		a.Text, a.Hook = r.Text, hookOf[plainText(r.Text)]
		res.Bodies = append(res.Bodies, a)
	}
	for _, r := range videos {
		a := conv(r)
		a.VideoID, a.AssetID = r.VideoID, assetOf[r.VideoID]
		res.Videos = append(res.Videos, a)
	}
	rankAssets(res.Bodies)
	rankAssets(res.Videos)
	if len(res.Bodies) > 0 && res.Bodies[0].Impressions >= MinAssetImpressions {
		top := res.Bodies[0]
		res.TopBody = &top
	}
	if len(res.Videos) > 0 && res.Videos[0].Impressions >= MinAssetImpressions {
		top := res.Videos[0]
		res.TopVideo = &top
	}
	return res
}

// rankAssets orders assets best first: those judged (enough impressions) before the rest, then
// results at the lowest cost, then the click rate.
func rankAssets(list []AssetResult) {
	ctr := func(a AssetResult) float64 {
		if a.Impressions == 0 {
			return 0
		}
		return float64(a.Clicks) / float64(a.Impressions)
	}
	cpr := func(a AssetResult) float64 { return a.Spend / float64(a.Results) }
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if ja, jb := a.Impressions >= MinAssetImpressions, b.Impressions >= MinAssetImpressions; ja != jb {
			return ja
		}
		if (a.Results > 0) != (b.Results > 0) {
			return a.Results > 0
		}
		if a.Results > 0 && cpr(a) != cpr(b) {
			return cpr(a) < cpr(b)
		}
		return ctr(a) > ctr(b)
	})
}

func parseCount(s string) int64 {
	var n int64
	for _, r := range s {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int64(r-'0')
	}
	return n
}

func parseMoney(s string) float64 {
	var f float64
	if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &f); err != nil {
		return 0
	}
	return f
}

// errSave marks a Saver failure inside a helper, so Step returns it instead of retrying Meta.
var errSave = errors.New("launch state not saved")

// uploadExtras uploads each extra's video for a dynamic launch, saving after each, so a retry
// resumes where it stopped.
func uploadExtras(ctx context.Context, g Graph, p Plan, st *State, save Saver) error {
	for len(st.Extras) < len(p.Extras) {
		st.Extras = append(st.Extras, ExtraState{})
	}
	for i, v := range p.Extras {
		x := &st.Extras[i]
		if x.AssetID == "" {
			x.AssetID = v.AssetID
		}
		if x.VideoID != "" {
			continue
		}
		id, err := g.UploadAdVideo(ctx, p.Token, p.AdAccountID, v.VideoURL, p.Name)
		if err != nil {
			return err
		}
		x.VideoID = id
		if err := save(ctx, *st); err != nil {
			return fmt.Errorf("%w: %v", errSave, err)
		}
	}
	return nil
}

// dynamicCreativeInput is the one dynamic creative of a launch: every uploaded video with its
// thumbnail, the bodies and titles, the website link. It records the feed on the state, so the
// per-asset results map back to the hooks and videos.
func dynamicCreativeInput(ctx context.Context, g Graph, p Plan, st *State) (meta.DynamicCreativeInput, error) {
	in := meta.DynamicCreativeInput{Name: p.Name, PageID: p.PageID, InstagramUserID: p.InstagramID, CTA: creativeCTA(p.Objective),
		Link: p.Link, Descriptions: []string{p.Description}, Titles: dynamicTitles(p), Features: p.CreativeFeatures}
	thumb, err := thumbnailFor(ctx, g, p.Token, st.VideoID, p.ThumbnailURL)
	if err != nil {
		return in, err
	}
	videos := []DynamicVideo{{AssetID: p.AssetID, VideoID: st.VideoID}}
	in.Videos = []meta.FeedVideo{{VideoID: st.VideoID, ThumbnailURL: thumb}}
	for i, x := range st.Extras {
		if x.VideoID == "" || i >= len(p.Extras) {
			continue
		}
		t, err := thumbnailFor(ctx, g, p.Token, x.VideoID, p.Extras[i].ThumbnailURL)
		if err != nil {
			return in, err
		}
		videos = append(videos, DynamicVideo{AssetID: x.AssetID, VideoID: x.VideoID})
		in.Videos = append(in.Videos, meta.FeedVideo{VideoID: x.VideoID, ThumbnailURL: t})
	}
	bodies := dynamicBodies(p)
	for _, b := range bodies {
		in.Bodies = append(in.Bodies, b.Text)
	}
	st.Dynamic.Bodies, st.Dynamic.Videos = bodies, videos
	return in, nil
}

// SaveDynamicResults writes the results at metadata.launch.state.dynamic.results with one
// atomic jsonb_set, so the rest of the launch and the other metadata keys stay as they are.
func SaveDynamicResults(ctx context.Context, db *ent.Client, campaignID uuid.UUID, r DynamicResults) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	col := campaign.FieldMetadata
	value := entsql.ExprFunc(func(bd *entsql.Builder) {
		bd.WriteString("jsonb_set(" + col + ", '{launch,state,dynamic,results}', ")
		bd.Arg(string(b))
		bd.WriteString("::jsonb, true)")
	})
	_, err = db.Campaign.Update().
		Where(campaign.IDEQ(campaignID), func(s *entsql.Selector) {
			s.Where(entsql.ExprP(s.C(col) + " -> 'launch' -> 'state' -> 'dynamic' IS NOT NULL"))
		}).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(col, value) }).
		Save(ctx)
	return err
}
