package google

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fakeAds(t *testing.T, h http.HandlerFunc) Ads {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok", LoginCustomerID: "999"}
}

func TestSpendStatus(t *testing.T) {
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get("login-customer-id") != "999" {
			t.Errorf("login-customer-id not sent")
		}
		if strings.Contains(body.Query, "billing_setup") {
			_, _ = w.Write([]byte(`{"results":[{"billingSetup":{"status":"PENDING"}},{"billingSetup":{"status":"APPROVED"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"customer":{"status":"ENABLED"}}]}`))
	})
	st, err := ads.SpendStatus(context.Background(), "123-456-7890")
	if err != nil || !st.CanSpend || st.Billing != "APPROVED" {
		t.Fatalf("status %+v err %v", st, err)
	}
}

// An invoicing account's approved account budget: the adjusted limit wins, an ended budget is
// skipped, FOREVER has no end, and an account without one reads nil.
func TestActiveAccountBudget(t *testing.T) {
	var query string
	answer := `{"results":[
		{"accountBudget":{"status":"APPROVED","approvedSpendingLimitMicros":"900000000","approvedSpendingLimitType":"","amountServedMicros":"100","approvedEndDateTime":"2026-11-01 00:00:00"}},
		{"accountBudget":{"status":"APPROVED","approvedSpendingLimitMicros":"50000000000","adjustedSpendingLimitMicros":"45000000000","amountServedMicros":"20000000000","approvedEndTimeType":"FOREVER"}}]}`
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		query = body.Query
		_, _ = w.Write([]byte(answer))
	})
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	b, err := ads.ActiveAccountBudget(context.Background(), "123-456-7890", now)
	if err != nil || b == nil || b.LimitMicros != 45000000000 || b.Unlimited || b.End != "" || b.LeftMicros() != 25000000000 {
		t.Fatalf("budget %+v err %v", b, err)
	}
	if !strings.Contains(query, "FROM account_budget WHERE account_budget.status = 'APPROVED'") || !strings.Contains(query, "amount_served_micros") {
		t.Fatalf("query %q", query)
	}
	answer = `{"results":[{"accountBudget":{"status":"APPROVED","approvedSpendingLimitType":"INFINITE","approvedEndDateTime":"2027-01-31 23:59:59"}}]}`
	if b, _ := ads.ActiveAccountBudget(context.Background(), "1", now); b == nil || !b.Unlimited || b.LeftMicros() != -1 || b.End != "2027-01-31 23:59:59" {
		t.Fatalf("unlimited %+v", b)
	}
	answer = `{"results":[]}`
	if b, err := ads.ActiveAccountBudget(context.Background(), "1", now); b != nil || err != nil {
		t.Fatalf("no budget %+v %v", b, err)
	}
}

func TestBudgetOptions(t *testing.T) {
	var path string
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(`{"recommendations":[{"campaignBudgetRecommendation":{"recommendedBudgetAmountMicros":"2000000000",
			"budgetOptions":[{"budgetAmountMicros":"1000000000","impact":{"potentialMetrics":{"clicks":40}}},
			{"budgetAmountMicros":"2000000000","impact":{"potentialMetrics":{"clicks":"75","conversions":3}}}]}}]}`))
	})
	opts, err := ads.BudgetOptions(context.Background(), "1", RecommendationInput{FinalURL: "https://x.test"})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v26/customers/1/recommendations:generate" || len(opts) != 2 || !opts[1].Recommended || opts[1].Clicks != 75 || opts[0].Recommended {
		t.Fatalf("path %s opts %+v", path, opts)
	}
}

func TestCreatePMaxOneAtomicMutate(t *testing.T) {
	var body struct {
		Ops []map[string]map[string]map[string]any `json:"mutateOperations"`
	}
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v26/customers/1234567890/googleAds:mutate" {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"mutateOperationResponses":[{"campaignBudgetResult":{"resourceName":"customers/1/campaignBudgets/5"}},{"campaignResult":{"resourceName":"customers/1/campaigns/7"}}]}`))
	})
	spec := PMaxSpec{Name: "MF run", DailyMicros: 1_500_000_000, Start: time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC),
		End: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), FinalURL: "https://shop.test",
		Headlines: []string{"a", "b", "c"}, LongHeadlines: []string{"long"}, Descriptions: []string{"d1", "d2"},
		BusinessName: "Shop", Logo: []byte{1}, Landscape: []byte{2}, Square: []byte{3}, YouTubeIDs: []string{"yt1"}, GeoTargets: []int64{2404}}
	rn, err := ads.CreatePMax(context.Background(), "123-456-7890", spec)
	if err != nil || rn != "customers/1/campaigns/7" {
		t.Fatalf("rn %q err %v", rn, err)
	}
	var campaign map[string]any
	var groupAt, firstLinkAt, video int
	for i, op := range body.Ops {
		for k, v := range op {
			switch k {
			case "campaignOperation":
				campaign = v["create"]
			case "assetGroupOperation":
				groupAt = i
			case "assetGroupAssetOperation":
				if firstLinkAt == 0 {
					firstLinkAt = i
				}
				if v["create"]["fieldType"] == "YOUTUBE_VIDEO" {
					video++
				}
			}
		}
	}
	if campaign["advertisingChannelType"] != "PERFORMANCE_MAX" || campaign["endDateTime"] != "2026-12-01 23:59:59" ||
		campaign["status"] != "ENABLED" || campaign["containsEuPoliticalAdvertising"] == nil {
		t.Fatalf("campaign = %v", campaign)
	}
	// Location targets people in the country, not people only interested in it.
	if geo, _ := campaign["geoTargetTypeSetting"].(map[string]any); geo["positiveGeoTargetType"] != "PRESENCE" {
		t.Fatalf("geo target type = %v", campaign["geoTargetTypeSetting"])
	}
	if groupAt == 0 || firstLinkAt < groupAt || video != 1 {
		t.Fatalf("asset group at %d, first link at %d, video links %d", groupAt, firstLinkAt, video)
	}
	if b := body.Ops[0]["campaignBudgetOperation"]["create"]; b["period"] != "DAILY" || b["amountMicros"] != "1500000000" || b["explicitlyShared"] != false {
		t.Fatalf("budget = %v", b)
	}
	// Every Google generation on, Final URL expansion off: clicks reach the ad's own page.
	want := map[string]string{"TEXT_ASSET_AUTOMATION": "OPTED_IN", "FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION": "OPTED_OUT",
		"GENERATE_ENHANCED_YOUTUBE_VIDEOS": "OPTED_IN", "GENERATE_IMAGE_ENHANCEMENT": "OPTED_IN",
		"GENERATE_IMAGE_EXTRACTION": "OPTED_IN", "AUTOMATED_VIDEO_CRAWL": "OPTED_IN"}
	s, _ := campaign["assetAutomationSettings"].([]any)
	if len(s) != len(want) {
		t.Fatalf("automation = %v", s)
	}
	for _, x := range s {
		m := x.(map[string]any)
		if want[m["assetAutomationType"].(string)] != m["assetAutomationStatus"] {
			t.Fatalf("automation %v", m)
		}
	}
	if campaign["brandGuidelinesEnabled"] != false {
		t.Fatalf("brand guidelines = %v", campaign["brandGuidelinesEnabled"])
	}
}

// With brand guidelines the business name and logos are campaign assets, the colours go on the
// campaign, extra pictures in every shape and up to 15 videos go in the group.
func TestCreatePMaxBrandGuidelinesAndMoreAssets(t *testing.T) {
	var body struct {
		Ops []map[string]map[string]map[string]any `json:"mutateOperations"`
	}
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"mutateOperationResponses":[{"campaignResult":{"resourceName":"customers/1/campaigns/7"}}]}`))
	})
	var vids []string
	for i := 0; i < 17; i++ {
		vids = append(vids, "v"+string(rune('a'+i)))
	}
	spec := PMaxSpec{Name: "MF run", DailyMicros: 1_000_000, Start: time.Now(), End: time.Now(), FinalURL: "https://mf.test/f/offer",
		Headlines: []string{"a", "b", "c"}, LongHeadlines: []string{"long"}, Descriptions: []string{"d1", "d2"},
		BusinessName: "Shop", Logo: []byte{1}, LandscapeLogo: []byte{9}, Landscape: []byte{2}, Square: []byte{3},
		Landscapes: [][]byte{{4}}, Squares: [][]byte{{5}}, Portraits: [][]byte{{6}, {7}}, YouTubeIDs: vids,
		BrandGuidelines: true, MainColor: "#112233", AccentColor: "#ffeedd"}
	if _, err := ads.CreatePMax(context.Background(), "1", spec); err != nil {
		t.Fatal(err)
	}
	campaignFields := map[string]int{}
	groupFields := map[string]int{}
	var campaign map[string]any
	for _, op := range body.Ops {
		if c, ok := op["campaignOperation"]; ok {
			campaign = c["create"]
		}
		if c, ok := op["campaignAssetOperation"]; ok {
			campaignFields[c["create"]["fieldType"].(string)]++
		}
		if c, ok := op["assetGroupAssetOperation"]; ok {
			groupFields[c["create"]["fieldType"].(string)]++
		}
	}
	if campaign["brandGuidelinesEnabled"] != true {
		t.Fatalf("brand guidelines = %v", campaign["brandGuidelinesEnabled"])
	}
	if bg, _ := campaign["brandGuidelines"].(map[string]any); bg["mainColor"] != "#112233" || bg["accentColor"] != "#FFEEDD" {
		t.Fatalf("brand colours = %v", campaign["brandGuidelines"])
	}
	if campaignFields["BUSINESS_NAME"] != 1 || campaignFields["LOGO"] != 1 || campaignFields["LANDSCAPE_LOGO"] != 1 {
		t.Fatalf("campaign assets = %v", campaignFields)
	}
	if groupFields["BUSINESS_NAME"] != 0 || groupFields["LOGO"] != 0 {
		t.Fatalf("brand assets also in the group: %v", groupFields)
	}
	if groupFields["MARKETING_IMAGE"] != 2 || groupFields["SQUARE_MARKETING_IMAGE"] != 2 || groupFields["PORTRAIT_MARKETING_IMAGE"] != 2 || groupFields["YOUTUBE_VIDEO"] != 15 {
		t.Fatalf("group assets = %v", groupFields)
	}
}

func TestCreatePMaxBookingSitelink(t *testing.T) {
	var body struct {
		Ops []map[string]map[string]map[string]any `json:"mutateOperations"`
	}
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"mutateOperationResponses":[{"campaignResult":{"resourceName":"customers/1/campaigns/7"}}]}`))
	})
	spec := PMaxSpec{Name: "MF run", DailyMicros: 1_000_000, Start: time.Now(), End: time.Now(), FinalURL: "https://mf.test/f/offer",
		Headlines: []string{"a", "b", "c"}, LongHeadlines: []string{"long"}, Descriptions: []string{"d1", "d2"},
		BusinessName: "Shop", Logo: []byte{1}, Landscape: []byte{2}, Square: []byte{3},
		Sitelinks: []Sitelink{{Text: "Book a call", URL: "https://mf.test/book/shop?utm_source=google"}, {Text: "bad", URL: "http://x"}}}
	if _, err := ads.CreatePMax(context.Background(), "1", spec); err != nil {
		t.Fatal(err)
	}
	var asset, link map[string]any
	var group map[string]any
	for _, op := range body.Ops {
		if a := op["assetOperation"]["create"]; a["sitelinkAsset"] != nil {
			asset = a
		}
		if l := op["campaignAssetOperation"]["create"]; l != nil {
			link = l
		}
		if g := op["assetGroupOperation"]["create"]; g != nil {
			group = g
		}
	}
	if asset == nil || asset["sitelinkAsset"].(map[string]any)["linkText"] != "Book a call" ||
		asset["finalUrls"].([]any)[0] != "https://mf.test/book/shop?utm_source=google" {
		t.Fatalf("sitelink asset = %v", asset)
	}
	if link == nil || link["fieldType"] != "SITELINK" || link["asset"] != asset["resourceName"] || link["campaign"] != "customers/1/campaigns/-2" {
		t.Fatalf("sitelink link = %v", link)
	}
	if group["finalUrls"].([]any)[0] != "https://mf.test/f/offer" {
		t.Fatalf("group = %v", group)
	}
}

func TestCreatePMaxRefusesAnIncompleteSpec(t *testing.T) {
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) { t.Error("called Google with an incomplete spec") })
	if _, err := ads.CreatePMax(context.Background(), "1", PMaxSpec{Name: "x"}); err == nil || !strings.Contains(err.Error(), "logo") {
		t.Fatalf("err = %v", err)
	}
}

func TestFindCampaignQuotesName(t *testing.T) {
	var q string
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		q = body.Query
		_, _ = w.Write([]byte(`{"results":[{"campaign":{"resourceName":"customers/1/campaigns/9"}}]}`))
	})
	rn, err := ads.FindCampaign(context.Background(), "1", "Mama's shop")
	if err != nil || rn != "customers/1/campaigns/9" || !strings.Contains(q, `Mama\'s shop`) {
		t.Fatalf("rn %q err %v q %s", rn, err, q)
	}
}

func TestCountryGeoTarget(t *testing.T) {
	if CountryGeoTarget("ke") != 2404 || CountryGeoTarget("ZZ") != 0 {
		t.Fatal("geo target")
	}
}
