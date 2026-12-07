package google

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The links read decodes Google's answers and keeps only assets that carry links; the JSON the
// assets view returns under "links" is exactly this.
func TestCampaignLinks(t *testing.T) {
	answers := map[string]string{
		"campaign":          `{"results":[{"campaign":{"resourceName":"customers/1/campaigns/7","id":"7","finalUrlSuffix":"utm_source=google","urlExpansionOptOut":false}}]}`,
		"asset_group":       `{"results":[{"assetGroup":{"id":"44","name":"Asset Group 1"}}]}`,
		"asset_group_asset": `{"results":[{"assetGroup":{"id":"44"},"assetGroupAsset":{"fieldType":"HEADLINE"},"asset":{"id":"11","type":"TEXT"}},{"assetGroup":{"id":"44"},"assetGroupAsset":{"fieldType":"MARKETING_IMAGE"},"asset":{"id":"12","type":"IMAGE","finalUrls":["https://hadia.example/"]}}]}`,
	}
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var q struct{ Query string }
		_ = json.Unmarshal(b, &q)
		queries = append(queries, q.Query)
		_, rest, _ := strings.Cut(q.Query, " FROM ")
		_, _ = io.WriteString(w, answers[strings.Fields(rest)[0]])
	}))
	defer srv.Close()
	ads := Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "t"}
	l, err := ads.CampaignLinks(context.Background(), "1", "7")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(l)
	want := `{"final_url_suffix":"utm_source=google","url_expansion_opt_out":false,"groups":[{"id":"44","name":"Asset Group 1","final_urls":[]}],` +
		`"assets":[{"group_id":"44","field_type":"MARKETING_IMAGE","asset_id":"12","asset_type":"IMAGE","final_urls":["https://hadia.example/"]}]}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	for _, q := range queries {
		if !strings.HasPrefix(q, "SELECT ") {
			t.Fatalf("read only: %s", q)
		}
	}
	if _, err := ads.CampaignLinks(context.Background(), "1", "7 OR 1=1"); err == nil {
		t.Fatal("a campaign id is digits only")
	}
}
