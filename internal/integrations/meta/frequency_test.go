package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Frequency is read as one total over the window, never per day (reach is not a sum of days).
func TestCampaignFrequency(t *testing.T) {
	var q url.Values
	var path string
	body := `{"data":[{"reach":"1200","frequency":"3.45"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, path = r.URL.Query(), r.URL.Path
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	from, to := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	f, err := c.CampaignFrequency(context.Background(), "tok", "c1", from, to)
	if err != nil || f != 3.45 {
		t.Fatalf("frequency %v, err %v", f, err)
	}
	if !strings.HasSuffix(path, "/c1/insights") || q.Get("fields") != "reach,frequency" || q.Get("time_increment") != "" ||
		q.Get("time_range") != `{"since":"2026-12-19","until":"2026-12-25"}` {
		t.Fatalf("path %s query %v", path, q)
	}
	body = `{"data":[]}`
	if f, err := c.CampaignFrequency(context.Background(), "tok", "c1", from, to); err != nil || f != 0 {
		t.Fatalf("no row is 0: %v %v", f, err)
	}
}

// Running ads are counted per ad set; a dynamic creative ad set or an asset feed creative mixes
// several creatives in one ad.
func TestCampaignAdsPerSet(t *testing.T) {
	var q url.Values
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, path = r.URL.Query(), r.URL.Path
		_, _ = w.Write([]byte(`{"data":[
			{"adset_id":"s1","adset":{"is_dynamic_creative":false},"creative":{"id":"k1"}},
			{"adset_id":"s2","adset":{"is_dynamic_creative":false},"creative":{"id":"k2"}},
			{"adset_id":"s2","adset":{"is_dynamic_creative":false},"creative":{"id":"k3"}},
			{"adset_id":"s3","adset":{"is_dynamic_creative":true},"creative":{"id":"k4"}},
			{"adset_id":"s4","adset":{},"creative":{"id":"k5","asset_feed_spec":{"videos":[{"video_id":"v1"},{"video_id":"v2"}]}}}
		]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	sets, err := c.CampaignAdsPerSet(context.Background(), "tok", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, "/c1/ads") || q.Get("effective_status") != `["ACTIVE"]` || !strings.Contains(q.Get("fields"), "is_dynamic_creative") {
		t.Fatalf("path %s query %v", path, q)
	}
	want := []AdSetAds{{"s1", 1, false}, {"s2", 2, false}, {"s3", 1, true}, {"s4", 1, true}}
	if len(sets) != len(want) {
		t.Fatalf("sets %+v", sets)
	}
	for i := range want {
		if sets[i] != want[i] {
			t.Fatalf("set %d = %+v, want %+v", i, sets[i], want[i])
		}
	}
}
