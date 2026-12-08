package adsmanager

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

func jsonInto(v any, s string) error { return json.Unmarshal([]byte(s), v) }

func dynamicPlan(now time.Time) Plan {
	p := plan(now)
	p.Objective, p.WhatsAppNumber, p.Link = "OUTCOME_TRAFFIC", "", "https://shop.example/offer"
	p.Message, p.Headline, p.Description = "Fresh bread daily in Westlands.", "Bread", "Open 7am"
	p.Dynamic, p.AssetID, p.PixelID, p.PixelEvent = true, "asset-main", "px1", "LEAD"
	p.Hooks = []string{"Still buying stale bread?", "Fresh bread daily", "Smell that crust?"}
	p.Extras = []Variant{{AssetID: "asset-b", VideoURL: "https://m/b.mp4", ThumbnailURL: "https://m/b.jpg"}}
	return p
}

// Owner 2026-12-08: a website boost with Test my hooks and videos runs as one dynamic creative
// ad: the ad set is dynamic and optimises for the pixel event (Meta's docs), both videos are
// uploaded, one asset feed creative carries the videos and the hook-led texts, and one ad is made.
func TestLaunchDynamicCreative(t *testing.T) {
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	g := &fakeGraph{review: []string{"PAUSED"}}
	p := dynamicPlan(now)
	p.ThumbnailURL = "https://m/a.jpg"
	save := func(context.Context, State) error { return nil }
	yes := func(context.Context) (bool, error) { return true, nil }
	ctx := context.Background()

	st, err := Step(ctx, g, p, State{}, now, yes, save)
	if err != nil || st.Stage != StageReview || st.Dynamic == nil {
		t.Fatalf("state: %+v %v", st, err)
	}
	if got := strings.Join(g.calls, ","); got != "campaign:PAUSED,adset,video,video,dynamic-creative,ad" {
		t.Fatalf("calls: %s", got)
	}
	in := g.adSetInput
	if !in.DynamicCreative || in.OptimizationGoal != "OFFSITE_CONVERSIONS" || in.PixelID != "px1" || in.CustomEventType != "LEAD" {
		t.Fatalf("ad set: %+v", in)
	}
	want := meta.DynamicCreativeInput{Name: "Holiday", PageID: "pg1", CTA: "LEARN_MORE", Link: "https://shop.example/offer",
		Videos: []meta.FeedVideo{{VideoID: "v1", ThumbnailURL: "https://m/a.jpg"}, {VideoID: "v2", ThumbnailURL: "https://m/b.jpg"}},
		Bodies: []string{"Fresh bread daily in Westlands.",
			"Still buying stale bread?\n\nFresh bread daily in Westlands.",
			"Smell that crust?\n\nFresh bread daily in Westlands."},
		Titles: []string{"Bread"}, Descriptions: []string{"Open 7am"}}
	if !reflect.DeepEqual(g.dynamic, want) {
		t.Fatalf("creative:\n got %+v\nwant %+v", g.dynamic, want)
	}
	if len(st.Dynamic.Bodies) != 3 || st.Dynamic.Bodies[1].Hook != "Still buying stale bread?" ||
		!reflect.DeepEqual(st.Dynamic.Videos, []DynamicVideo{{AssetID: "asset-main", VideoID: "v1"}, {AssetID: "asset-b", VideoID: "v2"}}) {
		t.Fatalf("feed kept for the results: %+v", st.Dynamic)
	}
	if len(st.Extras) != 1 || st.Extras[0].AdID != "" || st.Extras[0].VideoID != "v2" {
		t.Fatalf("an extra has no ad of its own: %+v", st.Extras)
	}
	st, _ = Step(ctx, g, p, st, now.Add(ReviewPoll), yes, save)
	if st.Stage != StageLive || strings.Join(g.statuses, ",") != "ad1:ACTIVE,as1:ACTIVE,c1:ACTIVE" {
		t.Fatalf("one ad goes live: %+v %v", st, g.statuses)
	}
}

// Every other boost keeps today's shape: WhatsApp, a leads instant form, no pixel, nothing to
// test, or the switch off (Dynamic false) never makes a dynamic ad set.
func TestDynamicOnlyForWebsiteBoostsWithAPixel(t *testing.T) {
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	cases := map[string]func(*Plan){
		"whatsapp":   func(p *Plan) { p.Objective = "OUTCOME_ENGAGEMENT" },
		"leads":      func(p *Plan) { p.Objective = "OUTCOME_LEADS" },
		"no pixel":   func(p *Plan) { p.PixelID = "" },
		"no link":    func(p *Plan) { p.Link = "" },
		"switch off": func(p *Plan) { p.Dynamic = false },
		"one of each": func(p *Plan) {
			p.Extras, p.Hooks = nil, nil
		},
	}
	for name, change := range cases {
		p := dynamicPlan(now)
		change(&p)
		if dynamicOn(p) {
			t.Errorf("%s: dynamic", name)
		}
	}
	g := &fakeGraph{review: []string{"PAUSED"}}
	p := dynamicPlan(now)
	p.PixelID = ""
	st, _ := Step(context.Background(), g, p, State{}, now, func(context.Context) (bool, error) { return true, nil },
		func(context.Context, State) error { return nil })
	if st.Dynamic != nil || g.adSetInput.DynamicCreative || g.adSetInput.OptimizationGoal != "LINK_CLICKS" || st.Stage != StageReview ||
		len(st.Extras) != 1 || st.Extras[0].AdID == "" {
		t.Fatalf("no pixel: the extras run as their own ads: %+v %+v", st, g.adSetInput)
	}
}

// Bodies: the boost's text first, then each hook leading it; a hook the text already opens on, a
// repeat or a text over Meta's 1024 characters is left out, and at most five bodies go.
func TestDynamicBodies(t *testing.T) {
	p := Plan{Message: "Fresh bread daily. Come early.", Hooks: []string{"fresh bread daily", "Hungry?", "hungry?", strings.Repeat("x", 1000), "A", "B", "C", "D"}}
	got := dynamicBodies(p)
	var hooks []string
	for _, b := range got {
		hooks = append(hooks, b.Hook)
	}
	if !reflect.DeepEqual(hooks, []string{"", "Hungry?", "A", "B", "C"}) || got[1].Text != "Hungry?\n\nFresh bread daily. Come early." {
		t.Fatalf("bodies: %+v", got)
	}
}

// Hooks come from the version: the chosen scored hook first, then the script's hooks, then the
// other scored ones, voice tags removed, never twice, at most four.
func TestVersionHooks(t *testing.T) {
	v := &ent.CreativeVersion{
		Copy: map[string]any{"script": map[string]any{"hooks": []any{"[warm] Dry skin?", "Glow in a week", "Dry skin?"}}},
		Metadata: map[string]any{"hook_scores": []any{
			map[string]any{"hook": "Glow in a week"},
			map[string]any{"hook": "Your skin, but softer", "chosen": true},
			map[string]any{"hook": "Tired of flakes?"},
			map[string]any{"hook": "Fifth hook"},
		}},
	}
	if got := VersionHooks(v); !reflect.DeepEqual(got, []string{"Your skin, but softer", "Dry skin?", "Glow in a week", "Tired of flakes?"}) {
		t.Fatalf("hooks: %v", got)
	}
	if VersionHooks(nil) != nil {
		t.Fatal("no version, no hooks")
	}
}

// The per-asset rows map back to hooks and Studio videos; the top asset needs enough
// impressions, then results at the lowest cost win.
func TestPickDynamicResults(t *testing.T) {
	ds := DynamicState{
		Bodies: []DynamicBody{{Text: "Bread."}, {Hook: "Hungry?", Text: "Hungry?\n\nBread."}, {Hook: "Smell it?", Text: "Smell it?\n\nBread."}},
		Videos: []DynamicVideo{{AssetID: "a1", VideoID: "v1"}, {AssetID: "a2", VideoID: "v2"}},
	}
	row := func(imp, clicks, spend string, leads string) meta.Insights {
		in := meta.Insights{Impressions: imp, Clicks: clicks, Spend: spend, Currency: "KES"}
		if leads != "" {
			_ = jsonInto(&in, `{"actions":[{"action_type":"offsite_conversion.fb_pixel_lead","value":"`+leads+`"}]}`)
		}
		return in
	}
	bodies := []meta.AssetRow{
		{Insights: row("5000", "50", "500", "5"), AssetID: "b1", Text: "Bread."},
		{Insights: row("4000", "80", "400", "8"), AssetID: "b2", Text: "Hungry?\n\nBread."},
		{Insights: row("300", "30", "30", "6"), AssetID: "b3", Text: "Smell it?\n\nBread."},
	}
	videos := []meta.AssetRow{
		{Insights: row("6000", "60", "600", ""), AssetID: "x1", VideoID: "v1"},
		{Insights: row("3000", "90", "300", ""), AssetID: "x2", VideoID: "v2"},
	}
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	r := PickDynamicResults(bodies, videos, ds, now)
	if r.TopBody == nil || r.TopBody.Hook != "Hungry?" || r.TopBody.Results != 8 || r.TopBody.Spend != 400 || r.TopBody.Impressions != 4000 {
		t.Fatalf("top body: %+v", r.TopBody)
	}
	if r.TopVideo == nil || r.TopVideo.AssetID != "a2" || r.TopVideo.VideoID != "v2" {
		t.Fatalf("top video (best click rate): %+v", r.TopVideo)
	}
	if r.Bodies[2].Hook != "Smell it?" || !r.ReadAt.Equal(now) {
		t.Fatalf("an unjudged asset ranks last: %+v", r.Bodies)
	}
	if got := PickDynamicResults(bodies[2:], nil, ds, now); got.TopBody != nil {
		t.Fatalf("too few impressions to call a winner: %+v", got.TopBody)
	}
}
