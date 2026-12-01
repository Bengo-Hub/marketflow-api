package adsmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
)

// fakeTikTokAds is TikTok's Marketing API for one ad account: it records every call and its body,
// and fails a path once when failOnce names it.
type fakeTikTokAds struct {
	mu       sync.Mutex
	calls    map[string]int
	bodies   map[string]map[string]any
	failOnce string
	coverAt  int // VideoCover answers a cover from this call on
	srv      *httptest.Server
}

func newFakeTikTokAds(t *testing.T) *fakeTikTokAds {
	f := &fakeTikTokAds{calls: map[string]int{}, bodies: map[string]map[string]any{}}
	var logo bytes.Buffer
	_ = jpeg.Encode(&logo, image.NewRGBA(image.Rect(0, 0, 200, 200)), nil)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		f.calls[p]++
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var m map[string]any
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &m)
			f.bodies[p] = m
		}
		if p == f.failOnce {
			f.failOnce = ""
			_, _ = io.WriteString(w, `{"code":40100,"message":"Ad text is too long"}`)
			return
		}
		switch p {
		case "/media/v.mp4":
			_, _ = w.Write([]byte("video-bytes"))
		case "/media/logo.jpg":
			_, _ = w.Write(logo.Bytes())
		case "/advertiser/info/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"balance":100,"currency":"KES"}]}}`)
		case "/pixel/list/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"pixels":[{"pixel_id":"px1","pixel_name":"Site"}]}}`)
		case "/campaign/get/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]}}`)
		case "/campaign/create/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"campaign_id":"c1"}}`)
		case "/adgroup/get/":
			if f.calls["/adgroup/create/"] == 0 {
				_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"adgroup_id":"g1","operation_status":"ENABLE","secondary_status":"ADGROUP_STATUS_NOT_DELIVER"}]}}`)
		case "/adgroup/create/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"adgroup_id":"g1"}}`)
		case "/file/video/ad/upload/":
			_, _ = io.WriteString(w, `{"code":0,"data":[{"video_id":"v9"}]}`)
		case "/file/video/ad/info/":
			if f.calls[p] < f.coverAt {
				_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"video_id":"v9"}]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"video_id":"v9","video_cover_url":"https://p16.tiktokcdn.com/c.jpg"}]}}`)
		case "/file/image/ad/upload/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"image_id":"img`+string(rune('0'+f.calls[p]))+`"}}`)
		case "/identity/create/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"identity_id":"i1"}}`)
		case "/ad/aco/create/", "/ad/create/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"ad_ids":["a1"]}}`)
		default:
			t.Errorf("unexpected %s", p)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTikTokAds) api() *TikTokAPI {
	return &TikTokAPI{Client: tiktok.NewClient().WithBase(f.srv.URL, f.srv.Client()), Download: f.srv.Client(),
		Token: func(context.Context, *ent.ConnectedAccount) (string, error) { return "tok", nil },
		Wait:  func(context.Context, time.Duration) error { return nil }}
}

func (f *fakeTikTokAds) n(p string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[p]
}

// In api mode the TikTok plan has no guided steps, links the ad's own destination, offers Smart
// Creative (config on by default, the owner's choice wins), finds the pixel and the country.
func TestPlanTikTokAPIMode(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, map[string]any{"platforms": []any{"tiktok"}, "daily_budget": map[string]any{"tiktok": float64(4000)}})
	withAdvertiser(t, db, tid, "KES")
	f := newFakeTikTokAds(t)
	h := runAdsHandler(db)
	h.RunAds.TikTok = f.api()
	h.AdLink = func(_ context.Context, _ *ent.CreativeVersion, source string) string {
		return "https://mf.test/p/soap?utm_source=" + source + "&utm_medium=paid"
	}
	ctx := context.Background()
	v := db.CreativeVersion.GetX(ctx, vid)
	settings := runads.Fallback()
	settings.TikTokMode = "api"
	pc := &planCtx{tenant: db.Tenant.GetX(ctx, tid), version: v, settings: settings, cur: "KES"}
	pp := PlatformPlan{Platform: runads.TikTok, Enabled: true, Days: 5, Setup: []PlanStep{}, Steps: []PlanStep{}, Blockers: []string{}, Notes: []string{}}
	off := false
	h.planTikTok(ctx, tid, pc, &pp, &runads.TierInput{Days: 5}, 4000, "KES", PlatformChoice{SmartCreative: &off})
	if pp.Mode != "api" || len(pp.Steps) != 0 || pp.Account == nil || pp.AccountTotal != 20000 {
		t.Fatalf("plan: %+v", pp)
	}
	if pp.Link != "https://mf.test/p/soap?utm_source=tiktok&utm_medium=paid" || pp.SmartCreative == nil || *pp.SmartCreative {
		t.Fatalf("link %q smart %v", pp.Link, pp.SmartCreative)
	}
	if pc.tiktokAPI.pixel != "px1" || pc.tiktokAPI.location != "192950" {
		t.Fatalf("target: %+v", pc.tiktokAPI)
	}
	// The balance TikTok shows (KES 100) is short of the KES 20,000 total: what to add, the
	// GlobalPay guide, and no refusal (a card on automatic payment still runs).
	if fu := pp.Funding; fu.Status != "low_balance" || fu.Shortfall != 19900 || fu.CanSpend != nil || fu.Balance == nil || *fu.Balance != 100 ||
		len(fu.Guide) == 0 || f.n("/advertiser/info/") != 1 || len(pp.Blockers) != 0 {
		t.Fatalf("funding: %+v blockers %v", fu, pp.Blockers)
	}
	// No saved identity: the identity needs a logo, a setup step only when the profile has none.
	if hasLogo := strings.HasPrefix(pc.tiktokAPI.logoURL, "http"); hasLogo != (len(pp.Setup) == 0) ||
		(!hasLogo && !strings.Contains(pp.Setup[0].Label, "logo")) {
		t.Fatalf("logo %q setup: %+v", pc.tiktokAPI.logoURL, pp.Setup)
	}
	items := tiktokChecklist(planCheckIn(pc, pp, runads.TierInput{}, "KES"))
	ids := map[string]string{}
	for _, o := range items {
		ids[o.ID] = o.Status
	}
	if ids["tiktok_smart_creative"] != OptInfo || ids["tiktok_pixel"] != OptApplied || ids["tiktok_placement"] != OptApplied {
		t.Fatalf("checklist: %v", ids)
	}
	// Without the Marketing API deps the setting alone keeps TikTok guided.
	h.RunAds.TikTok = nil
	pp2 := PlatformPlan{Platform: runads.TikTok, Enabled: true, Days: 5}
	h.planTikTok(ctx, tid, &planCtx{tenant: pc.tenant, version: v, settings: settings, cur: "KES"}, &pp2, &runads.TierInput{Days: 5}, 4000, "KES", PlatformChoice{})
	if pp2.Mode != "guided" || pp2.SmartCreative != nil || len(pp2.Steps) < 3 {
		t.Fatalf("guided: %+v", pp2)
	}
	if fp1, fp2 := planFingerprint(&RunPlan{Platforms: []PlatformPlan{pp}}, 0), planFingerprint(&RunPlan{Platforms: []PlatformPlan{withSmart(pp, true)}}, 0); fp1 == fp2 {
		t.Fatal("switching Smart Creative must change the plan's fingerprint")
	}
}

// A balance that covers the total can spend and needs no guide.
func TestTikTokBalanceView(t *testing.T) {
	v := tiktokBalanceView(250.5, "USD", 140, "https://ads.tiktok.com/pay")
	if v.CanSpend == nil || !*v.CanSpend || v.Status != "prepaid" || v.Shortfall != 0 || v.Guide != nil ||
		!strings.Contains(v.Detail, "USD 250.5") || v.Link != "https://ads.tiktok.com/pay" {
		t.Fatalf("covered: %+v", v)
	}
	v = tiktokBalanceView(139.2, "USD", 140, "")
	if v.CanSpend != nil || v.Status != "low_balance" || v.Shortfall != 1 || !strings.Contains(v.Detail, "add at least USD 1") {
		t.Fatalf("short: %+v", v)
	}
}

func withSmart(pp PlatformPlan, on bool) PlatformPlan {
	pp.SmartCreative = &on
	return pp
}

// One confirmed plan makes one campaign, ad group, video, cover, identity and Smart Creative ad;
// a refusal on the ad keeps what was made, and confirming again resumes without a second
// campaign or upload.
func TestLaunchTikTokResumes(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	ctx := context.Background()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("tiktok").SetAccountType("tiktok_advertiser").SetExternalID("7123").
		SetDisplayName("Shop").SetStatus("active").SetMetadata(map[string]any{"currency": "USD"}).SaveX(ctx)
	t.Cleanup(func() { _ = db.ConnectedAccount.DeleteOneID(acc.ID).Exec(ctx) })
	f := newFakeTikTokAds(t)
	f.failOnce, f.coverAt = "/ad/aco/create/", 2
	h := runAdsHandler(db)
	h.RunAds.TikTok = f.api()
	h.RunAds.Fetch = f.srv.Client()
	asset := &ent.CreativeAsset{ID: uuid.New(), URL: f.srv.URL + "/media/v.mp4"}
	pc := &planCtx{tenant: db.Tenant.GetX(ctx, tid), version: db.CreativeVersion.GetX(ctx, vid), asset: asset, settings: runads.Fallback(), cur: "USD", tiktok: acc,
		tiktokAPI: &tiktokTarget{landing: "https://mf.test/p/soap?utm_source=tiktok", location: "192950", smart: true, pixel: "px1", logoURL: f.srv.URL + "/media/logo.jpg"}}
	pp := PlatformPlan{Platform: runads.TikTok, Enabled: true, Daily: 20, Days: 7, Total: 140, AccountDaily: 20, AccountTotal: 140,
		Account: &PlanAccount{ConnectedID: acc.ID.String(), ExternalID: "7123", Currency: "USD"}}
	key := strings.Repeat("b", 32)

	res := h.launchTikTok(ctx, tid, pc, pp, key)
	if res.Status != "failed" || !strings.Contains(res.Message, "Ad text is too long") || res.External != "c1" {
		t.Fatalf("first: %+v", res)
	}
	ag := f.bodies["/adgroup/create/"]
	if ag["budget_mode"] != "BUDGET_MODE_TOTAL" || ag["budget"] != float64(140) || ag["schedule_start_time"] != "2026-11-24 09:05:00" ||
		ag["schedule_end_time"] != "2026-12-01 09:05:00" || ag["campaign_id"] != "c1" {
		t.Fatalf("adgroup: %v", ag)
	}
	if f.bodies["/campaign/create/"]["objective_type"] != "TRAFFIC" || f.n("/file/video/ad/info/") != 2 {
		t.Fatalf("campaign %v, cover reads %d", f.bodies["/campaign/create/"], f.n("/file/video/ad/info/"))
	}
	if md := db.ConnectedAccount.GetX(ctx, acc.ID).Metadata; md["tiktok_identity_id"] != "i1" {
		t.Fatalf("identity not kept: %v", md)
	}

	res = h.launchTikTok(ctx, tid, pc, pp, key)
	if res.Status != "created" || res.External != "c1" || !strings.Contains(res.Message, "not deliver") {
		t.Fatalf("second: %+v", res)
	}
	for _, p := range []string{"/campaign/create/", "/adgroup/create/", "/file/video/ad/upload/", "/identity/create/"} {
		if f.n(p) != 1 {
			t.Fatalf("%s called %d times", p, f.n(p))
		}
	}
	aco := f.bodies["/ad/aco/create/"]
	cm := aco["common_material"].(map[string]any)
	if cm["identity_id"] != "i1" || cm["is_smart_creative"] != true || aco["adgroup_id"] != "g1" {
		t.Fatalf("smart ad: %v", aco)
	}
	titles := aco["title_list"].([]any)
	if len(titles) < 2 || titles[0].(map[string]any)["title"] != "Soft skin soap" {
		t.Fatalf("titles: %v", titles)
	}
	if res := h.launchTikTok(ctx, tid, pc, pp, key); res.Status != "created" || f.n("/ad/aco/create/") != 2 {
		t.Fatalf("third: %+v acos %d", res, f.n("/ad/aco/create/"))
	}
	row := db.Campaign.Query().Where(campaign.TenantIDEQ(tid)).OnlyX(ctx)
	if row.Status != CampaignActive || nested(row.Metadata, "tiktok")["campaign_id"] != "c1" {
		t.Fatalf("row: %s %v", row.Status, row.Metadata)
	}

	// Smart Creative off: one manual ad with the first text and call to action.
	pc.tiktokAPI.smart = false
	key2 := strings.Repeat("c", 32)
	f.bodies["/ad/create/"] = nil
	if res := h.launchTikTok(ctx, tid, pc, pp, key2); res.Status != "created" {
		t.Fatalf("manual: %+v", res)
	}
	cr := f.bodies["/ad/create/"]["creatives"].([]any)[0].(map[string]any)
	if cr["call_to_action"] != "LEARN_MORE" || cr["tracking_pixel_id"] != "px1" || cr["identity_id"] != "i1" {
		t.Fatalf("manual creative: %v", cr)
	}
	if f.n("/identity/create/") != 1 {
		t.Fatal("the saved identity must be reused")
	}
}

func TestTikTokHelpers(t *testing.T) {
	if got := noEmoji("Soap \U0001F9FC now ✨"); got != "Soap  now " {
		t.Fatalf("noEmoji = %q", got)
	}
	if c := tiktokCTAs("https://x.test/book/soap?utm_source=tiktok"); c[0] != "BOOK_NOW" {
		t.Fatal(c)
	}
	if a, b := requestID("k", "campaign"), requestID("k", "adgroup"); a == b || a != requestID("k", "campaign") || strings.HasPrefix(a, "-") {
		t.Fatal(a, b)
	}
	if humanStatus("ADGROUP_STATUS_NOT_DELIVER") != "not deliver" {
		t.Fatal(humanStatus("ADGROUP_STATUS_NOT_DELIVER"))
	}
}
