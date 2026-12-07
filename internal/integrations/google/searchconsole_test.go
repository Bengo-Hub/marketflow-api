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

func scTest(t *testing.T, h http.HandlerFunc) SearchConsole {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return SearchConsole{Base: srv.URL, AccessToken: "tok", Sleep: func(context.Context, time.Duration) {}}
}

// The sitemap submit escapes the property and the feed whole, so a site URL's slashes stay in one
// path segment as Google expects.
func TestSubmitSitemapPath(t *testing.T) {
	var got string
	c := scTest(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.EscapedPath()
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if err := c.SubmitSitemap(context.Background(), "https://app.example.com/", "https://app.example.com/sitemap.xml"); err != nil {
		t.Fatal(err)
	}
	want := "PUT /webmasters/v3/sites/https:%2F%2Fapp.example.com%2F/sitemaps/https:%2F%2Fapp.example.com%2Fsitemap.xml"
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

// One tenant's results on the platform's property come from a page filter on its prefix.
func TestSearchAnalyticsBodyAndRows(t *testing.T) {
	c := scTest(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["startDate"] != "2026-12-06" || body["endDate"] != "2026-12-06" || body["rowLimit"].(float64) != 25000 {
			t.Errorf("body %v", body)
		}
		groups, _ := json.Marshal(body["dimensionFilterGroups"])
		if !strings.Contains(string(groups), `"expression":"/p/acme"`) {
			t.Errorf("no page filter: %s", groups)
		}
		_, _ = w.Write([]byte(`{"rows":[{"keys":["aloe gel","https://app.example.com/p/acme"],"clicks":3,"impressions":120,"ctr":0.025,"position":7.2}]}`))
	})
	day := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	rows, err := c.SearchAnalytics(context.Background(), "sc-domain:example.com",
		SCQuery{Start: day, End: day, Dimensions: []string{"query", "page"}, PagePrefix: "/p/acme", RowLimit: 99999})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Keys[0] != "aloe gel" || rows[0].Impressions != 120 {
		t.Fatalf("rows %+v", rows)
	}
}

// A busy server is tried scAttempts times and then given up; a refusal is not retried.
func TestSearchConsoleRetryAndGiveUp(t *testing.T) {
	calls := 0
	c := scTest(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := c.Sites(context.Background()); err == nil || calls != scAttempts {
		t.Fatalf("err %v after %d calls, want failure after %d", err, calls, scAttempts)
	}
	calls = 0
	c = scTest(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"User does not have sufficient permission"}}`))
	})
	_, err := c.Sites(context.Background())
	if err == nil || calls != 1 || !strings.Contains(err.Error(), "sufficient permission") {
		t.Fatalf("err %v after %d calls", err, calls)
	}
}

func TestInspectAndSites(t *testing.T) {
	c := scTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/urlInspection/index:inspect":
			_, _ = w.Write([]byte(`{"inspectionResult":{"indexStatusResult":{"verdict":"PASS","coverageState":"Submitted and indexed","lastCrawlTime":"2026-12-05T08:00:00Z"}}}`))
		case "/webmasters/v3/sites":
			_, _ = w.Write([]byte(`{"siteEntry":[{"siteUrl":"sc-domain:example.com","permissionLevel":"siteOwner"},{"siteUrl":"https://x.com/","permissionLevel":"siteUnverifiedUser"}]}`))
		}
	})
	in, err := c.Inspect(context.Background(), "sc-domain:example.com", "https://app.example.com/f/offer")
	if err != nil || !in.Indexed() || in.LastCrawl.IsZero() {
		t.Fatalf("%+v %v", in, err)
	}
	sites, err := c.Sites(context.Background())
	if err != nil || len(sites) != 2 || !sites[0].Verified() || sites[1].Verified() {
		t.Fatalf("%+v %v", sites, err)
	}
}
