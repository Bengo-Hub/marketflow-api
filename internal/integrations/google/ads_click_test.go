package google

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The click's campaign is read from click_view for one day, with the gclid quoted.
func TestCampaignForGclid(t *testing.T) {
	var query string
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		query = body.Query
		_, _ = w.Write([]byte(`{"results":[{"campaign":{"resourceName":"customers/1/campaigns/2345","id":"2345","name":"Codevertex PMax"},"clickView":{"gclid":"EAIa"}}]}`))
	})
	day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c, ok, err := ads.CampaignForGclid(context.Background(), "201-895-8413", "EAIa'x", day)
	if err != nil || !ok || c.ID != "2345" || c.Name != "Codevertex PMax" {
		t.Fatalf("campaign %+v ok %v err %v", c, ok, err)
	}
	if !strings.Contains(query, "FROM click_view") || !strings.Contains(query, "segments.date = '2026-12-01'") ||
		!strings.Contains(query, `click_view.gclid = 'EAIa\'x'`) {
		t.Fatalf("query %q", query)
	}
}

// No row (another day, or not visible yet) is not found and not an error; an empty gclid asks nothing.
func TestCampaignForGclidNotFound(t *testing.T) {
	calls := 0
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	if _, ok, err := ads.CampaignForGclid(context.Background(), "1", "abc", time.Now()); ok || err != nil {
		t.Fatalf("ok %v err %v", ok, err)
	}
	if _, ok, err := ads.CampaignForGclid(context.Background(), "1", "", time.Now()); ok || err != nil || calls != 1 {
		t.Fatalf("empty gclid: ok %v err %v calls %d", ok, err, calls)
	}
}
