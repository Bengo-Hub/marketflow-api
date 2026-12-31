package meta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A fake Graph that checks the documented launch shapes: everything PAUSED, lifetime budget with
// an end time, special_ad_categories never missing, the WhatsApp call to action.
func TestAdsLaunchShapes(t *testing.T) {
	forms := map[string]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(b))
		forms[r.URL.Path] = f
		switch r.URL.Path {
		case "/v27.0/act_77/adsets":
			_, _ = w.Write([]byte(`{"id":"as1"}`))
		case "/v27.0/act_77/advideos":
			_, _ = w.Write([]byte(`{"id":"vid1"}`))
		case "/v27.0/act_77/adcreatives":
			_, _ = w.Write([]byte(`{"id":"cr1"}`))
		case "/v27.0/act_77/ads":
			_, _ = w.Write([]byte(`{"id":"ad1"}`))
		case "/v27.0/biz1/adaccount":
			_, _ = w.Write([]byte(`{"id":"act_88"}`))
		case "/v27.0/ad1":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"effective_status":"DISAPPROVED","ad_review_feedback":{"global":{"Misleading claims":"The ad promises a result."},"placement_specific":{"instagram":{"Misleading claims":"The ad promises a result.","Text":"Too small."}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()
	start := time.Date(2026, 11, 5, 6, 0, 0, 0, time.UTC)

	if _, err := c.CreateAdSet(ctx, "t", "77", AdSetInput{LifetimeBudget: 500000, Start: start}); err == nil {
		t.Fatal("a lifetime budget without an end must be refused before any call")
	}
	as, err := c.CreateAdSet(ctx, "t", "act_77", AdSetInput{Name: "Holiday", CampaignID: "c1", LifetimeBudget: 500000,
		Start: start, End: start.AddDate(0, 0, 7), OptimizationGoal: "CONVERSATIONS", DestinationType: "WHATSAPP",
		PageID: "pg1", Countries: []string{"KE"}, AgeMin: 18})
	if err != nil || as != "as1" {
		t.Fatalf("ad set: %v", err)
	}
	f := forms["/v27.0/act_77/adsets"]
	if f.Get("status") != "PAUSED" || f.Get("lifetime_budget") != "500000" || f.Get("end_time") == "" || f.Get("destination_type") != "WHATSAPP" {
		t.Fatalf("ad set form: %v", f)
	}
	// A daily budget (owner, 2026-12-08) sends daily_budget and no lifetime_budget; with no end it
	// sends no end_time and runs until paused.
	if _, err := c.CreateAdSet(ctx, "t", "act_77", AdSetInput{Name: "Daily", CampaignID: "c1", DailyBudget: 70000, Start: start,
		OptimizationGoal: "LINK_CLICKS", PageID: "pg1", Countries: []string{"KE"}}); err != nil {
		t.Fatalf("daily ad set: %v", err)
	}
	if d := forms["/v27.0/act_77/adsets"]; d.Get("daily_budget") != "70000" || d.Has("lifetime_budget") || d.Has("end_time") {
		t.Fatalf("daily ad set form: %v", d)
	}
	if _, err := c.CreateAdSet(ctx, "t", "act_77", AdSetInput{DailyBudget: 70000, Start: start, End: start.AddDate(0, 0, 3)}); err != nil {
		t.Fatalf("daily ad set with an end: %v", err)
	}
	if d := forms["/v27.0/act_77/adsets"]; d.Get("daily_budget") != "70000" || d.Get("end_time") == "" {
		t.Fatalf("a daily ad set keeps its end time: %v", d)
	}
	if _, err := c.CreateAdSet(ctx, "t", "act_77", AdSetInput{DailyBudget: 70000, Start: start, End: start.Add(-time.Hour)}); err == nil {
		t.Fatal("a daily ad set ending before it starts must be refused")
	}
	var tg map[string]any
	_ = json.Unmarshal([]byte(f.Get("targeting")), &tg)
	if tg["age_min"] != float64(18) || !strings.Contains(f.Get("targeting"), `"KE"`) || !strings.Contains(f.Get("promoted_object"), "pg1") {
		t.Fatalf("targeting: %v", f)
	}

	if _, err := c.UploadAdVideo(ctx, "t", "77", "https://media.example/v.mp4", "Holiday"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateAdCreative(ctx, "t", "77", CreativeInput{Name: "x", PageID: "pg1", VideoID: "vid1", CTA: "WHATSAPP_MESSAGE", Message: "Hi"}); err != nil {
		t.Fatal(err)
	}
	if spec := forms["/v27.0/act_77/adcreatives"].Get("object_story_spec"); !strings.Contains(spec, `"app_destination":"WHATSAPP"`) {
		t.Fatalf("creative spec: %s", spec)
	}
	// Advantage+ creative: each free feature opted in on its own (v22 and later).
	if dof := forms["/v27.0/act_77/adcreatives"].Get("degrees_of_freedom_spec"); dof !=
		`{"creative_features_spec":{"inline_comment":{"enroll_status":"OPT_IN"},"product_extensions":{"enroll_status":"OPT_OUT"},"video_auto_crop":{"enroll_status":"OPT_IN"}}}` {
		t.Fatalf("degrees of freedom: %s", dof)
	}
	// Other products beside the ad only when the list names it.
	if s := featureSpec([]string{"product_extensions"}); s != `{"creative_features_spec":{"product_extensions":{"enroll_status":"OPT_IN"}}}` {
		t.Fatalf("named: %s", s)
	}
	// An empty list opts in nothing and opts out of the defaults explicitly (owner, 2026-12-01).
	if s := featureSpec([]string{}); strings.Contains(s, "OPT_IN") || !strings.Contains(s, "OPT_OUT") {
		t.Fatalf("an empty feature list: %s", s)
	}
	if _, err := c.CreateAd(ctx, "t", "77", "Holiday", "as1", "cr1"); err != nil || forms["/v27.0/act_77/ads"].Get("status") != "PAUSED" {
		t.Fatalf("ad: %v %v", err, forms["/v27.0/act_77/ads"])
	}
	if err := c.SetStatus(ctx, "t", "ad1", "DELETED"); err == nil {
		t.Fatal("only ACTIVE or PAUSED")
	}
	rev, err := c.GetAdReview(ctx, "t", "ad1")
	if err != nil || rev.EffectiveStatus != "DISAPPROVED" || strings.Join(rev.Reasons(), " ") != "The ad promises a result. Too small." {
		t.Fatalf("review: %+v %v", rev, err)
	}
	if id, err := c.CreateKESAdAccount(ctx, "t", "biz1", "Boi KES", "pg1"); err != nil || id != "act_88" ||
		forms["/v27.0/biz1/adaccount"].Get("timezone_id") != "78" || forms["/v27.0/biz1/adaccount"].Get("currency") != "KES" {
		t.Fatalf("ad account: %v %v", id, forms["/v27.0/biz1/adaccount"])
	}
}

// A lead ad: the instant form is made on the Page with the Page token, and the video creative's
// SIGN_UP button carries the form id with Meta's documented fb.me link.
func TestLeadFormAndCreative(t *testing.T) {
	forms := map[string]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(b))
		forms[r.URL.Path] = f
		switch r.URL.Path {
		case "/v27.0/pg1/leadgen_forms":
			_, _ = w.Write([]byte(`{"id":"form9"}`))
		default:
			_, _ = w.Write([]byte(`{"id":"cr1"}`))
		}
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()

	id, err := c.CreateLeadForm(ctx, "page-tok", "pg1", LeadFormInput{Name: "Holiday form", PrivacyURL: "https://shop.example/privacy", Questions: []string{"FULL_NAME", "PHONE"}, FollowUpURL: "https://shop.example/"})
	f := forms["/v27.0/pg1/leadgen_forms"]
	if err != nil || id != "form9" || f.Get("access_token") != "page-tok" ||
		f.Get("questions") != `[{"key":"full_name","type":"FULL_NAME"},{"key":"phone_number","type":"PHONE"}]` ||
		f.Get("privacy_policy") != `{"link_text":"Privacy policy","url":"https://shop.example/privacy"}` || f.Get("follow_up_action_url") != "https://shop.example/" {
		t.Fatalf("form: %v %v %v", id, err, f)
	}
	if _, err := c.CreateLeadForm(ctx, "page-tok", "pg1", LeadFormInput{Name: "c", PrivacyURL: "https://p", Questions: []string{"PHONE"}, AskWhatsAppConsent: true, FollowUpURL: "https://p/"}); err != nil {
		t.Fatal(err)
	}
	if q := forms["/v27.0/pg1/leadgen_forms"].Get("questions"); !strings.Contains(q, `"key":"whatsapp_consent"`) || !strings.Contains(q, `"type":"CUSTOM"`) {
		t.Fatalf("consent question missing: %s", q)
	}
	if _, err := c.CreateLeadForm(ctx, "page-tok", "pg1", LeadFormInput{Name: "x", Questions: []string{"EMAIL"}}); err == nil {
		t.Fatal("a form without a privacy policy must be refused before calling Meta")
	}

	if _, err := c.CreateAdCreative(ctx, "t", "act_77", CreativeInput{Name: "n", PageID: "pg1", VideoID: "v1", CTA: "SIGN_UP", LeadFormID: "form9"}); err != nil {
		t.Fatal(err)
	}
	spec := forms["/v27.0/act_77/adcreatives"].Get("object_story_spec")
	if !strings.Contains(spec, `"call_to_action":{"type":"SIGN_UP","value":{"lead_gen_form_id":"form9","link":"http://fb.me/"}}`) {
		t.Fatalf("creative spec: %s", spec)
	}
}

func TestGraphErrorRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"Calls to this api have exceeded the rate limit.","code":613}}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	_, err := c.AdAccounts(context.Background(), "t")
	var ge *GraphError
	if !errors.As(err, &ge) || !ge.RateLimited() {
		t.Fatalf("rate limit not recognised: %v", err)
	}
}

func TestInsightsResults(t *testing.T) {
	var ins Insights
	_ = json.Unmarshal([]byte(`{"actions":[{"action_type":"lead","value":"4"},{"action_type":"onsite_conversion.lead_grouped","value":"4"},
	  {"action_type":"onsite_conversion.messaging_conversation_started_7d","value":"9"},{"action_type":"link_click","value":"40"}]}`), &ins)
	leads, convs := ins.Results()
	if leads != 4 || convs != 9 {
		t.Fatalf("overlapping lead types count once: leads=%d conversations=%d", leads, convs)
	}
}

// Sprint 18 L17: the ad account check reads the account's country (business_country_code).
func TestAdAccountHealthReadsCountry(t *testing.T) {
	var fields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fields = r.URL.Query().Get("fields")
		_, _ = w.Write([]byte(`{"id":"act_1","currency":"KES","account_status":1,"business_country_code":"KE"}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	a, err := c.AdAccountHealth(context.Background(), "tok", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fields, "business_country_code") || a.Country != "KE" {
		t.Fatalf("fields %q country %q", fields, a.Country)
	}
}

// Budget optimiser (away decision 23): per-ad lifetime totals of one ad set.
func TestGetAdLifetimeInsights(t *testing.T) {
	var q url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.Query()
		_, _ = w.Write([]byte(`{"data":[{"ad_id":"a1","spend":"120.50","actions":[{"action_type":"lead","value":"3"}]},{"ad_id":"a2","spend":"80"}]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	rows, err := c.GetAdLifetimeInsights(context.Background(), "tok", "as1")
	if err != nil || len(rows) != 2 || rows[0].AdID != "a1" {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	if q.Get("level") != "ad" || q.Get("date_preset") != "maximum" {
		t.Fatalf("query %v", q)
	}
	if leads, _ := rows[0].Results(); leads != 3 {
		t.Fatalf("leads %d", leads)
	}
}

// The learning loop's wider fields, and the optimiser's own fields again when Meta refuses them.
func TestGetAdLifetimeInsightsVideoFieldsAndNarrowFallback(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f := r.URL.Query().Get("fields")
		asked = append(asked, f)
		if strings.Contains(f, "video_thruplay") && len(asked) == 1 {
			_, _ = w.Write([]byte(`{"data":[{"ad_id":"a1","impressions":"1000","clicks":"20","ctr":"2.0","spend":"50","actions":[{"action_type":"video_view","value":"300"},{"action_type":"lead","value":"2"}],"video_thruplay_watched_actions":[{"action_type":"video_view","value":"90"}]}]}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"(#100) unknown field"}}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	rows, err := c.GetAdLifetimeInsights(context.Background(), "tok", "as1")
	if err != nil || len(rows) != 1 || rows[0].ThreeSecondViews() != 300 || rows[0].ThruPlayCount() != 90 || rows[0].Impressions != "1000" {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	// Second read: the wide list is refused, the basic one is too: one retry only, then the error.
	if _, err := c.GetAdLifetimeInsights(context.Background(), "tok", "as1"); err == nil || len(asked) != 3 || asked[2] != adLifetimeFieldsBasic {
		t.Fatalf("asked %v err %v; want the basic fields once after the refusal", asked, err)
	}
}

// Advantage+ audience is sent explicitly (on: ages become suggestions; off: 0); a creative opted
// out sends OPT_OUT for the default features (plan M2, read 2026-12-01).
func TestAdvantageAudienceAndCreativeOptOut(t *testing.T) {
	forms := map[string]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(b))
		forms[r.URL.Path] = f
		_, _ = w.Write([]byte(`{"id":"x1"}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()
	start := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	on, off := true, false
	in := AdSetInput{Name: "A", CampaignID: "c1", LifetimeBudget: 500000, Start: start, End: start.AddDate(0, 0, 7),
		OptimizationGoal: "LINK_CLICKS", PageID: "pg1", Countries: []string{"KE"}, AgeMin: 30, AgeMax: 50, AdvantageAudience: &on}
	if _, err := c.CreateAdSet(ctx, "t", "act_77", in); err != nil {
		t.Fatal(err)
	}
	var tg map[string]any
	_ = json.Unmarshal([]byte(forms["/v27.0/act_77/adsets"].Get("targeting")), &tg)
	if ta, _ := tg["targeting_automation"].(map[string]any); ta["advantage_audience"] != float64(1) || tg["age_min"] != float64(25) || tg["age_max"] != nil {
		t.Fatalf("advantage on: %v", tg)
	}
	in.AdvantageAudience = &off
	_, _ = c.CreateAdSet(ctx, "t", "act_77", in)
	tg = nil
	_ = json.Unmarshal([]byte(forms["/v27.0/act_77/adsets"].Get("targeting")), &tg)
	if ta, _ := tg["targeting_automation"].(map[string]any); ta["advantage_audience"] != float64(0) || tg["age_min"] != float64(30) || tg["age_max"] != float64(50) {
		t.Fatalf("advantage off: %v", tg)
	}
	if _, err := c.CreateAdCreative(ctx, "t", "act_77", CreativeInput{Name: "A", PageID: "pg1", VideoID: "v1", CTA: "LEARN_MORE", Link: "https://x.test", Features: []string{}}); err != nil {
		t.Fatal(err)
	}
	dof := forms["/v27.0/act_77/adcreatives"].Get("degrees_of_freedom_spec")
	if !strings.Contains(dof, `"video_auto_crop":{"enroll_status":"OPT_OUT"}`) || strings.Contains(dof, "OPT_IN") {
		t.Fatalf("opt out: %s", dof)
	}
	_, _ = c.CreateAdCreative(ctx, "t", "act_77", CreativeInput{Name: "A", PageID: "pg1", VideoID: "v1", CTA: "LEARN_MORE", Link: "https://x.test"})
	if dof := forms["/v27.0/act_77/adcreatives"].Get("degrees_of_freedom_spec"); !strings.Contains(dof, `"video_auto_crop":{"enroll_status":"OPT_IN"}`) {
		t.Fatalf("default: %s", dof)
	}
}
