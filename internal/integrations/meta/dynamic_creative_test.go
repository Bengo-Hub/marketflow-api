package meta

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A fake Graph checks the exact dynamic creative request shapes (docs read 2026-12-08): the ad
// set with is_dynamic_creative and the pixel event under OFFSITE_CONVERSIONS, and one creative
// whose asset_feed_spec carries the videos, bodies, titles, descriptions, one website link, one
// call to action type and the SINGLE_VIDEO format.
func TestDynamicCreativeRequestShape(t *testing.T) {
	forms := map[string]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(b))
		forms[r.URL.Path] = f
		switch r.URL.Path {
		case "/v27.0/act_77/adsets":
			_, _ = w.Write([]byte(`{"id":"as1"}`))
		case "/v27.0/act_77/adcreatives":
			_, _ = w.Write([]byte(`{"id":"cr1"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()
	start := time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC)

	if _, err := c.CreateAdSet(ctx, "t", "act_77", AdSetInput{Name: "Bread", CampaignID: "c1", LifetimeBudget: 500000,
		Start: start, End: start.AddDate(0, 0, 7), OptimizationGoal: "OFFSITE_CONVERSIONS", PageID: "pg1", Countries: []string{"KE"},
		DynamicCreative: true, PixelID: "px1", CustomEventType: "LEAD"}); err != nil {
		t.Fatal(err)
	}
	as := forms["/v27.0/act_77/adsets"]
	if as.Get("is_dynamic_creative") != "true" || as.Get("optimization_goal") != "OFFSITE_CONVERSIONS" ||
		as.Get("promoted_object") != `{"custom_event_type":"LEAD","pixel_id":"px1"}` || as.Get("status") != "PAUSED" || as.Has("destination_type") {
		t.Fatalf("ad set form: %v", as)
	}

	id, err := c.CreateDynamicCreative(ctx, "t", "act_77", DynamicCreativeInput{Name: "Bread", PageID: "pg1", InstagramUserID: "ig1",
		Videos:       []FeedVideo{{VideoID: "v1", ThumbnailURL: "https://m/a.jpg"}, {VideoID: "v2"}, {VideoID: "v1"}},
		Bodies:       []string{"Fresh bread.", "Hungry?\n\nFresh bread.", "fresh  bread.", ""},
		Titles:       []string{"Bread"},
		Descriptions: []string{"Open 7am", ""},
		CTA:          "LEARN_MORE", Link: "https://shop.example/offer", Features: []string{}})
	if err != nil || id != "cr1" {
		t.Fatalf("creative: %v %v", id, err)
	}
	cr := forms["/v27.0/act_77/adcreatives"]
	wantFeed := `{"ad_formats":["SINGLE_VIDEO"],"bodies":[{"text":"Fresh bread."},{"text":"Hungry?\n\nFresh bread."}],` +
		`"call_to_action_types":["LEARN_MORE"],"descriptions":[{"text":"Open 7am"}],"link_urls":[{"website_url":"https://shop.example/offer"}],` +
		`"titles":[{"text":"Bread"}],"videos":[{"thumbnail_url":"https://m/a.jpg","video_id":"v1"},{"video_id":"v2"}]}`
	if got := cr.Get("asset_feed_spec"); got != wantFeed {
		t.Fatalf("asset_feed_spec:\n got %s\nwant %s", got, wantFeed)
	}
	if got := cr.Get("object_story_spec"); got != `{"instagram_user_id":"ig1","page_id":"pg1"}` {
		t.Fatalf("object_story_spec: %s", got)
	}
	if dof := cr.Get("degrees_of_freedom_spec"); !strings.Contains(dof, "OPT_OUT") {
		t.Fatalf("opted out features carry over: %s", dof)
	}
}

// Meta's limits are kept before any call: nothing to vary, no https link, or a body over 1024
// characters dropped; at most 10 videos and 5 texts of each kind.
func TestAssetFeedSpecLimits(t *testing.T) {
	base := DynamicCreativeInput{Videos: []FeedVideo{{VideoID: "v1"}}, Bodies: []string{"a", "b"}, CTA: "LEARN_MORE", Link: "https://x.example"}
	if _, err := AssetFeedSpec(base); err != nil {
		t.Fatal(err)
	}
	one := base
	one.Bodies = []string{"a", strings.Repeat("b", MaxFeedBodyRunes+1)}
	if _, err := AssetFeedSpec(one); err == nil {
		t.Fatal("a single video and a single valid text test nothing")
	}
	noLink := base
	noLink.Link = "http://x.example"
	if _, err := AssetFeedSpec(noLink); err == nil {
		t.Fatal("an https link is required")
	}
	many := base
	for i := 0; i < 12; i++ {
		many.Videos = append(many.Videos, FeedVideo{VideoID: "v" + string(rune('a'+i))})
		many.Bodies = append(many.Bodies, "text "+string(rune('a'+i)))
	}
	spec, err := AssetFeedSpec(many)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(spec["videos"].([]map[string]any)); n != MaxFeedVideos {
		t.Fatalf("videos %d", n)
	}
	if n := len(spec["bodies"].([]map[string]any)); n != MaxFeedTexts {
		t.Fatalf("bodies %d", n)
	}
}

// The per-asset read: one asset breakdown on the ad's lifetime, the asset object mapped.
func TestAdAssetInsights(t *testing.T) {
	var q url.Values
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, path = r.URL.Query(), r.URL.Path
		if q.Get("breakdowns") == BreakdownVideo {
			_, _ = w.Write([]byte(`{"data":[{"impressions":"900","clicks":"9","spend":"90","video_asset":{"video_id":"v2","id":"55"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"impressions":"1200","clicks":"30","spend":"120.5","account_currency":"KES",` +
			`"actions":[{"action_type":"offsite_conversion.fb_pixel_lead","value":"4"}],"body_asset":{"text":"Hungry?","id":"44"}},{"impressions":"1"}]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	rows, err := c.AdAssetInsights(context.Background(), "tok", "ad1", BreakdownBody)
	if err != nil || len(rows) != 1 || rows[0].Text != "Hungry?" || rows[0].AssetID != "44" || rows[0].Impressions != "1200" {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	if leads, _ := rows[0].Results(); leads != 4 {
		t.Fatalf("leads %d", leads)
	}
	if path != "/v27.0/ad1/insights" || q.Get("breakdowns") != "body_asset" || q.Get("date_preset") != "maximum" ||
		q.Get("fields") != "impressions,clicks,spend,actions,account_currency" {
		t.Fatalf("request %s %v", path, q)
	}
	rows, err = c.AdAssetInsights(context.Background(), "tok", "ad1", BreakdownVideo)
	if err != nil || len(rows) != 1 || rows[0].VideoID != "v2" || rows[0].AssetID != "55" {
		t.Fatalf("video rows %+v err %v", rows, err)
	}
	if _, err := c.AdAssetInsights(context.Background(), "tok", "ad1", "age"); err == nil {
		t.Fatal("only the asset breakdowns MarketFlow reads")
	}
}
