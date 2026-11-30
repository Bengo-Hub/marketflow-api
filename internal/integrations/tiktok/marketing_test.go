package tiktok

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The Marketing API request shapes Run ads sends (TikTok API for Business v1.3, read 2026-12-01).
func TestTrafficCampaignAndAdGroupShapes(t *testing.T) {
	f := &fakeTikTok{body: `{"code":0,"data":{"campaign_id":"c1"}}`}
	c := f.client(t)
	ctx := context.Background()
	id, err := c.CreateTrafficCampaign(ctx, "tok", "adv1", "MarketFlow Soap abc", "42")
	if err != nil || id != "c1" {
		t.Fatalf("campaign: %q %v", id, err)
	}
	want := map[string]any{"advertiser_id": "adv1", "campaign_name": "MarketFlow Soap abc", "objective_type": "TRAFFIC",
		"budget_mode": "BUDGET_MODE_INFINITE", "request_id": "42"}
	if f.path != "/campaign/create/" || f.token != "tok" || len(f.payload) != len(want) {
		t.Fatalf("campaign request: %s %v", f.path, f.payload)
	}
	for k, v := range want {
		if f.payload[k] != v {
			t.Errorf("campaign %s = %v, want %v", k, f.payload[k], v)
		}
	}

	f.body = `{"code":0,"data":{"adgroup_id":"g1"}}`
	start := time.Date(2026, 12, 1, 9, 5, 0, 0, time.FixedZone("EAT", 3*3600))
	gid, err := c.CreateAdGroup(ctx, "tok", AdGroupSpec{AdvertiserID: "adv1", CampaignID: "c1", Name: "n", Budget: 140,
		Start: start, End: start.AddDate(0, 0, 7), LocationIDs: []string{"192950"}, RequestID: "43"})
	if err != nil || gid != "g1" {
		t.Fatalf("adgroup: %q %v", gid, err)
	}
	p := f.payload
	if f.path != "/adgroup/create/" || p["budget_mode"] != "BUDGET_MODE_TOTAL" || p["budget"] != float64(140) ||
		p["schedule_type"] != "SCHEDULE_START_END" || p["schedule_start_time"] != "2026-12-01 06:05:00" ||
		p["schedule_end_time"] != "2026-12-08 06:05:00" || p["promotion_type"] != "WEBSITE" ||
		p["placement_type"] != "PLACEMENT_TYPE_AUTOMATIC" || p["optimization_goal"] != "CLICK" || p["billing_event"] != "CPC" ||
		p["bid_type"] != "BID_TYPE_NO_BID" || p["pacing"] != "PACING_MODE_SMOOTH" || p["campaign_id"] != "c1" || p["request_id"] != "43" {
		t.Fatalf("adgroup request: %v", p)
	}
	if loc, _ := p["location_ids"].([]any); len(loc) != 1 || loc[0] != "192950" {
		t.Fatalf("location_ids: %v", p["location_ids"])
	}

	f.body = `{"code":0,"data":{"list":[{"adgroup_id":"g1","operation_status":"ENABLE","secondary_status":"ADGROUP_STATUS_NOT_DELIVER"}]}}`
	gs, err := c.AdGroups(ctx, "tok", "adv1", "c1")
	if err != nil || len(gs) != 1 || gs[0].SecondaryStatus != "ADGROUP_STATUS_NOT_DELIVER" {
		t.Fatalf("adgroups: %+v %v", gs, err)
	}
	var filt map[string][]string
	if err := json.Unmarshal([]byte(f.query.Get("filtering")), &filt); f.path != "/adgroup/get/" || err != nil || filt["campaign_ids"][0] != "c1" {
		t.Fatalf("adgroup get: %s %v", f.path, f.query)
	}

	f.body = `{"code":40002,"message":"No permission"}`
	if _, err := c.CreateAdGroup(ctx, "tok", AdGroupSpec{}); err == nil {
		t.Fatal("a refusal is an error")
	} else if ae, ok := err.(*APIError); !ok || ae.Code != 40002 {
		t.Fatalf("refusal: %v", err)
	}
}

func TestVideoUploadIsMultipartWithSignature(t *testing.T) {
	video := []byte("not really an mp4")
	var got map[string]string
	var file []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/file/video/ad/upload/" || r.Header.Get("Access-Token") != "tok" {
			t.Errorf("request %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		got = map[string]string{}
		for k, v := range r.MultipartForm.Value {
			got[k] = v[0]
		}
		fh := r.MultipartForm.File["video_file"][0]
		rf, _ := fh.Open()
		file, _ = io.ReadAll(rf)
		_, _ = io.WriteString(w, `{"code":0,"data":[{"video_id":"v9","video_cover_url":"https://p16.tiktokcdn.com/c.jpg"}]}`)
	}))
	defer srv.Close()
	c := NewClient().WithBase(srv.URL, srv.Client())
	up, err := c.UploadVideo(context.Background(), "tok", "adv1", "marketflow-x.mp4", video)
	if err != nil || up.VideoID != "v9" || up.CoverURL == "" {
		t.Fatalf("upload: %+v %v", up, err)
	}
	sum := md5.Sum(video)
	if got["advertiser_id"] != "adv1" || got["upload_type"] != "UPLOAD_BY_FILE" || got["file_name"] != "marketflow-x.mp4" ||
		got["video_signature"] != hex.EncodeToString(sum[:]) || string(file) != string(video) {
		t.Fatalf("form: %v file %q", got, file)
	}
}

func TestImageIdentityAndCoverShapes(t *testing.T) {
	f := &fakeTikTok{body: `{"code":0,"data":{"image_id":"img1"}}`}
	c := f.client(t)
	ctx := context.Background()
	id, err := c.UploadImageByURL(ctx, "tok", "adv1", "cover.jpg", "https://p16.tiktokcdn.com/c.jpg")
	if err != nil || id != "img1" || f.path != "/file/image/ad/upload/" || f.payload["upload_type"] != "UPLOAD_BY_URL" ||
		f.payload["image_url"] != "https://p16.tiktokcdn.com/c.jpg" || f.payload["file_name"] != "cover.jpg" {
		t.Fatalf("image: %q %v %s %v", id, err, f.path, f.payload)
	}
	f.body = `{"code":0,"data":{"identity_id":"i1"}}`
	if id, err := c.CreateIdentity(ctx, "tok", "adv1", "Soap Ltd", "img1"); err != nil || id != "i1" ||
		f.path != "/identity/create/" || f.payload["display_name"] != "Soap Ltd" || f.payload["image_uri"] != "img1" {
		t.Fatalf("identity: %q %v %v", id, err, f.payload)
	}
	f.body = `{"code":0,"data":{"list":[{"video_id":"v9","video_cover_url":"https://c"}]}}`
	if u, err := c.VideoCover(ctx, "tok", "adv1", "v9"); err != nil || u != "https://c" || f.path != "/file/video/ad/info/" || f.query.Get("video_ids") != `["v9"]` {
		t.Fatalf("cover: %q %v %v", u, err, f.query)
	}
}

func TestAdBodies(t *testing.T) {
	s := AdSpec{AdvertiserID: "adv1", AdgroupID: "g1", Name: "n", IdentityID: "i1", VideoID: "v9", CoverID: "img1",
		Texts:       []string{"Soft skin", "soft skin", "Made in Nairobi", "a", "b", "c", "d"},
		CTAs:        []string{"LEARN_MORE", "SIGN_UP", "CONTACT_US", "BOOK_NOW"},
		LandingURL:  "https://x.test/p/soap?utm_source=tiktok",
		DisplayName: "Soap Ltd", PixelID: "px1"}
	f := &fakeTikTok{body: `{"code":0,"data":{"ad_ids":["a1"]}}`}
	c := f.client(t)
	ctx := context.Background()
	ids, err := c.CreateAd(ctx, "tok", s)
	if err != nil || len(ids) != 1 || f.path != "/ad/create/" {
		t.Fatalf("ad: %v %v %s", ids, err, f.path)
	}
	cr := f.payload["creatives"].([]any)[0].(map[string]any)
	if cr["identity_type"] != "CUSTOMIZED_USER" || cr["identity_id"] != "i1" || cr["ad_format"] != "SINGLE_VIDEO" || cr["video_id"] != "v9" ||
		cr["image_ids"].([]any)[0] != "img1" || cr["ad_text"] != "Soft skin" || cr["call_to_action"] != "LEARN_MORE" ||
		cr["landing_page_url"] != s.LandingURL || cr["tracking_pixel_id"] != "px1" || cr["display_name"] != "Soap Ltd" || f.payload["adgroup_id"] != "g1" {
		t.Fatalf("manual creative: %v", cr)
	}

	f.body = `{"code":0,"data":{}}`
	if err := c.CreateSmartAd(ctx, "tok", s); err != nil || f.path != "/ad/aco/create/" {
		t.Fatalf("smart: %v %s", err, f.path)
	}
	p := f.payload
	titles, ctas := p["title_list"].([]any), p["call_to_action_list"].([]any)
	if len(titles) != 5 || titles[1].(map[string]any)["title"] != "Made in Nairobi" || len(ctas) != 3 {
		t.Fatalf("smart lists: %v %v", titles, ctas)
	}
	cm := p["common_material"].(map[string]any)
	if cm["is_smart_creative"] != true || cm["identity_type"] != "CUSTOMIZED_USER" || cm["tracking_info"].(map[string]any)["tracking_pixel_id"] != "px1" {
		t.Fatalf("common_material: %v", cm)
	}
	mi := p["media_info_list"].([]any)[0].(map[string]any)["media_info"].(map[string]any)
	if mi["video_info"].(map[string]any)["video_id"] != "v9" || mi["image_info"].([]any)[0].(map[string]any)["web_uri"] != "img1" {
		t.Fatalf("media_info: %v", mi)
	}
	if p["landing_page_urls"].([]any)[0].(map[string]any)["landing_page_url"] != s.LandingURL {
		t.Fatalf("landing: %v", p["landing_page_urls"])
	}
}
