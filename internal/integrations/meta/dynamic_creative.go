package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Dynamic creative (read 2026-12-08: developers.facebook.com/documentation/ads-commerce/marketing-api/
// ad-creative/asset-feed-spec/dynamic-creative, .../asset-feed-spec/options and .../asset-feed-spec/
// insights). One creative carries an asset_feed_spec with several videos, bodies, titles and
// descriptions, and Meta delivers the best mix per impression. The ad set must be created with
// is_dynamic_creative=true and holds exactly one ad; for OUTCOME_TRAFFIC (and SALES, ENGAGEMENT,
// LEADS) its optimization_goal must be OFFSITE_CONVERSIONS. A dynamic creative ad cannot be
// deleted or archived, only its ad set: MarketFlow pauses it instead.

// Asset feed limits from Meta's options page: at most 10 videos, 5 bodies, 5 titles, 5
// descriptions, 5 link URLs and 5 call to action types, 30 assets in all; a body at most 1024
// characters, a title or description at most 255.
const (
	MaxFeedVideos     = 10
	MaxFeedTexts      = 5
	MaxFeedAssets     = 30
	MaxFeedBodyRunes  = 1024
	MaxFeedTitleRunes = 255
	DynamicAdFormat   = "SINGLE_VIDEO"
)

// FeedVideo is one video of the asset feed.
type FeedVideo struct {
	VideoID      string
	ThumbnailURL string
}

// DynamicCreativeInput is a dynamic creative for a website (OUTCOME_TRAFFIC) boost.
type DynamicCreativeInput struct {
	Name, PageID, InstagramUserID string
	Videos                        []FeedVideo
	Bodies, Titles, Descriptions  []string
	// CTA is the one call to action type (LEARN_MORE) and Link the website it opens.
	CTA, Link string
	// Features as CreativeInput.Features.
	Features []string
}

// FeedTexts keeps the texts Meta accepts: trimmed, non-empty, each within maxRunes, the first of
// each repeat only (case and spacing ignored), at most limit.
func FeedTexts(list []string, maxRunes, limit int) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		s = strings.TrimSpace(s)
		key := strings.ToLower(strings.Join(strings.Fields(s), " "))
		if s == "" || seen[key] || utf8.RuneCountInString(s) > maxRunes {
			continue
		}
		seen[key] = true
		out = append(out, s)
		if len(out) == limit {
			break
		}
	}
	return out
}

// AssetFeedSpec builds the asset_feed_spec of a dynamic video creative within Meta's limits. It
// fails when nothing would vary or a required part is missing, so a bad feed never reaches Meta.
func AssetFeedSpec(in DynamicCreativeInput) (map[string]any, error) {
	var videos []map[string]any
	seen := map[string]bool{}
	for _, v := range in.Videos {
		if v.VideoID == "" || seen[v.VideoID] || len(videos) == MaxFeedVideos {
			continue
		}
		seen[v.VideoID] = true
		e := map[string]any{"video_id": v.VideoID}
		if v.ThumbnailURL != "" {
			e["thumbnail_url"] = v.ThumbnailURL
		}
		videos = append(videos, e)
	}
	bodies := FeedTexts(in.Bodies, MaxFeedBodyRunes, MaxFeedTexts)
	titles := FeedTexts(in.Titles, MaxFeedTitleRunes, MaxFeedTexts)
	descs := FeedTexts(in.Descriptions, MaxFeedTitleRunes, MaxFeedTexts)
	switch {
	case len(videos) == 0 || len(bodies) == 0:
		return nil, fmt.Errorf("meta dynamic creative: at least one video and one ad text are required")
	case len(videos) < 2 && len(bodies) < 2 && len(titles) < 2:
		return nil, fmt.Errorf("meta dynamic creative: two or more videos or texts are needed to test")
	case !strings.HasPrefix(in.Link, "https://") || in.CTA == "":
		return nil, fmt.Errorf("meta dynamic creative: a website link (https) and a call to action are required")
	}
	texts := func(list []string) []map[string]any {
		out := make([]map[string]any, 0, len(list))
		for _, s := range list {
			out = append(out, map[string]any{"text": s})
		}
		return out
	}
	spec := map[string]any{
		"videos":               videos,
		"bodies":               texts(bodies),
		"link_urls":            []map[string]any{{"website_url": in.Link}},
		"call_to_action_types": []string{in.CTA},
		"ad_formats":           []string{DynamicAdFormat},
	}
	if len(titles) > 0 {
		spec["titles"] = texts(titles)
	}
	if len(descs) > 0 {
		spec["descriptions"] = texts(descs)
	}
	if n := len(videos) + len(bodies) + len(titles) + len(descs) + 2; n > MaxFeedAssets {
		return nil, fmt.Errorf("meta dynamic creative: %d assets, Meta allows %d", n, MaxFeedAssets)
	}
	return spec, nil
}

// CreateDynamicCreative creates a dynamic creative (POST /act_{id}/adcreatives with
// object_story_spec {page_id, instagram_user_id} and asset_feed_spec).
func (c *Client) CreateDynamicCreative(ctx context.Context, token, actID string, in DynamicCreativeInput) (string, error) {
	feed, err := AssetFeedSpec(in)
	if err != nil {
		return "", err
	}
	story := map[string]any{"page_id": in.PageID}
	if in.InstagramUserID != "" {
		story["instagram_user_id"] = in.InstagramUserID
	}
	sj, _ := json.Marshal(story)
	fj, _ := json.Marshal(feed)
	form := url.Values{"name": {in.Name}, "object_story_spec": {string(sj)}, "asset_feed_spec": {string(fj)}, "access_token": {token}}
	if dof := featureSpec(in.Features); dof != "" {
		form.Set("degrees_of_freedom_spec", dof)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.postJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"/adcreatives", form, &out); err != nil {
		return "", fmt.Errorf("meta dynamic creative: %w", err)
	}
	return out.ID, nil
}

// AssetRow is one asset's lifetime numbers in a dynamic creative ad: the body text or the video,
// with Meta's asset id.
type AssetRow struct {
	Insights
	AssetID string
	Text    string // body_asset, title_asset
	VideoID string // video_asset
}

// Asset breakdowns MarketFlow reads (insights page: body_asset returns {text, id}; video_asset
// returns the asset id and, by the asset feed's shape, its video_id).
const (
	BreakdownBody  = "body_asset"
	BreakdownVideo = "video_asset"
)

// AdAssetInsights reads one dynamic creative ad's lifetime results broken down by one asset type
// (GET /{ad_id}/insights?breakdowns=body_asset). Asset breakdowns support impressions, clicks,
// spend, reach, actions and action_values only.
func (c *Client) AdAssetInsights(ctx context.Context, token, adID, breakdown string) ([]AssetRow, error) {
	if token == "" || adID == "" || (breakdown != BreakdownBody && breakdown != BreakdownVideo) {
		return nil, fmt.Errorf("meta asset insights: a token, an ad id and body_asset or video_asset are required")
	}
	q := url.Values{"breakdowns": {breakdown}, "fields": {"impressions,clicks,spend,actions,account_currency"},
		"date_preset": {"maximum"}, "limit": {"50"}, "access_token": {token}}
	var out struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(adID)+"/insights?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta asset insights: %w", err)
	}
	rows := make([]AssetRow, 0, len(out.Data))
	for _, raw := range out.Data {
		var r AssetRow
		if json.Unmarshal(raw, &r.Insights) != nil {
			continue
		}
		var asset map[string]json.RawMessage
		_ = json.Unmarshal(raw, &asset)
		var ref struct {
			ID      string `json:"id"`
			Text    string `json:"text"`
			VideoID string `json:"video_id"`
		}
		if b, ok := asset[breakdown]; !ok || json.Unmarshal(b, &ref) != nil {
			continue
		}
		r.AssetID, r.Text, r.VideoID = ref.ID, ref.Text, ref.VideoID
		rows = append(rows, r)
	}
	return rows, nil
}
