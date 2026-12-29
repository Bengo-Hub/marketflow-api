package google

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCampaignExtras(t *testing.T) {
	var sent []string
	a := adsServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = append(sent, body.Query)
		if strings.Contains(body.Query, "FROM customer_asset") {
			_, _ = io.WriteString(w, `{"results":[{"customerAsset":{"fieldType":"CALLOUT","source":"ADVERTISER"},"asset":{"calloutAsset":{"calloutText":"M-Pesa accepted"}}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[
			{"campaign":{"id":"2"},"campaignAsset":{"fieldType":"SITELINK","source":"AUTOMATICALLY_CREATED"},"asset":{"finalUrls":["https://shop.example.com/p"],"sitelinkAsset":{"linkText":"See our products"}}},
			{"campaign":{"id":"2"},"campaignAsset":{"fieldType":"LEAD_FORM","source":"ADVERTISER"},"asset":{"leadFormAsset":{"headline":"Talk to us"}}},
			{"campaign":{"id":"2"},"campaignAsset":{"fieldType":"LOGO"},"asset":{}}]}`)
	})
	got, err := a.CampaignExtras(context.Background(), "1", "2")
	if err != nil {
		t.Fatal(err)
	}
	want := []Extra{
		{Kind: "sitelink", Text: "See our products", URL: "https://shop.example.com/p", Source: SourceGoogle},
		{Kind: "lead_form", Text: "Talk to us", Source: SourceOurs},
		{Kind: "callout", Text: "M-Pesa accepted", Source: SourceOurs, Account: true},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %+v want %+v", i, got[i], want[i])
		}
	}
	for _, q := range sent {
		if !selects(q, "asset.lead_form_asset.headline") {
			t.Errorf("query: %s", q)
		}
	}
	if _, err := a.CampaignExtras(context.Background(), "1", "2 OR 1=1"); err == nil {
		t.Error("a campaign id with words was sent to Google")
	}
}

func TestAutomaticAssets(t *testing.T) {
	a := adsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"asset":{"id":"7","type":"YOUTUBE_VIDEO","source":"AUTOMATICALLY_CREATED","youtubeVideoAsset":{"youtubeVideoId":"abc"}}}]}`)
	})
	got, err := a.AutomaticAssets(context.Background(), "1")
	if err != nil || len(got) != 1 || got[0].ID != "7" || got[0].YouTubeID != "abc" || got[0].Source != SourceGoogle {
		t.Fatalf("%+v %v", got, err)
	}
}
