package google

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The read-back tells Google's assets from ours by asset_group_asset.source.
func TestCampaignAssetsSource(t *testing.T) {
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.Contains(body.Query, "FROM asset_group_asset"):
			// performance_label is gone from asset_group_asset: asking for it fails the whole read.
			if !strings.Contains(body.Query, "asset_group_asset.source") || !strings.Contains(body.Query, "campaign.id = 24538030746") ||
				strings.Contains(body.Query, "performance_label") || !strings.Contains(body.Query, "asset_group_asset.primary_status") ||
				!strings.Contains(body.Query, "asset_group_asset.policy_summary.policy_topic_entries") {
				t.Errorf("query %s", body.Query)
			}
			_, _ = w.Write([]byte(`{"results":[
			{"assetGroup":{"id":"6779714290"},"assetGroupAsset":{"fieldType":"YOUTUBE_VIDEO","source":"ADVERTISER","status":"ENABLED","primaryStatus":"NOT_ELIGIBLE","policySummary":{"approvalStatus":"APPROVED_LIMITED","policyTopicEntries":[{"topic":"HEALTH_IN_PERSONALIZED_ADS","type":"LIMITED"},{"topic":"BRAND_NAMES","type":"DESCRIPTIVE"}]}},"asset":{"id":"1","type":"YOUTUBE_VIDEO","youtubeVideoAsset":{"youtubeVideoId":"abc"}}},
			{"assetGroup":{"id":"6779714290"},"assetGroupAsset":{"fieldType":"MARKETING_IMAGE","source":"AUTOMATICALLY_CREATED","status":"ENABLED","primaryStatus":"ELIGIBLE","policySummary":{"approvalStatus":"APPROVED","policyTopicEntries":[{"topic":"BRAND_NAMES","type":"DESCRIPTIVE"}]}},"asset":{"id":"2","type":"IMAGE","imageAsset":{"fullSize":{"url":"https://tpc.googlesyndication.com/x.jpg","widthPixels":"1200","heightPixels":"628"}}}}]}`))
		case strings.Contains(body.Query, "FROM asset_group "):
			_, _ = w.Write([]byte(`{"results":[{"assetGroup":{"id":"6779714290","name":"Asset Group 1 (lead page)","adStrength":"AVERAGE","status":"ENABLED","primaryStatusReasons":["ASSET_GROUP_LIMITED","CAMPAIGN_PAUSED"]}}]}`))
		default:
			t.Errorf("unexpected query %s", body.Query)
		}
	})
	groups, err := ads.CampaignAssets(context.Background(), "1", "24538030746")
	if err != nil || len(groups) != 1 || len(groups[0].Assets) != 2 {
		t.Fatalf("groups %+v err %v", groups, err)
	}
	g := groups[0]
	if g.AdStrength != "AVERAGE" || g.Assets[0].Source != SourceOurs || g.Assets[0].YouTubeID != "abc" {
		t.Fatalf("first asset %+v", g.Assets[0])
	}
	if a := g.Assets[1]; a.Source != SourceGoogle || a.ImageURL == "" || a.Width != 1200 || a.PrimaryStatus != "ELIGIBLE" {
		t.Fatalf("google asset %+v", a)
	}
	// In a paused campaign every asset is NOT_ELIGIBLE: only the review says which one Google limits.
	if a := g.Assets[0]; a.Approval != "APPROVED_LIMITED" || len(a.PolicyTopics) != 1 || a.PolicyTopics[0] != "HEALTH_IN_PERSONALIZED_ADS" {
		t.Fatalf("limited asset %+v", a)
	}
	if a := g.Assets[1]; a.Approval != "" || a.PolicyTopics != nil {
		t.Fatalf("an approved asset carries no reason: %+v", a)
	}
	// The group can be limited although no asset is, and an asset's reason can stand outside its review.
	if g.Approval != "APPROVED_LIMITED" {
		t.Fatalf("limited group %+v", g)
	}
	for reason, want := range map[string]string{"ASSET_APPROVED_LABELED": "APPROVED_LIMITED", "ASSET_DISAPPROVED": "DISAPPROVED", "ASSET_LINK_PAUSED": ""} {
		if a := assetRowOf(map[string]any{"assetGroupAsset": map[string]any{"primaryStatusReasons": []any{reason}}}); a.Approval != want {
			t.Errorf("%s: %q", reason, a.Approval)
		}
	}
	if _, err := ads.CampaignAssets(context.Background(), "1", "1 OR 1=1"); err == nil {
		t.Fatal("a campaign id that is not digits must be refused")
	}
}

// Search themes go to assetGroupSignals:mutate with partial failure; a refused theme is named.
func TestAddSearchThemesPartialFailure(t *testing.T) {
	var body struct {
		Operations []struct {
			Create struct {
				AssetGroup  string `json:"assetGroup"`
				SearchTheme struct {
					Text string `json:"text"`
				} `json:"searchTheme"`
			} `json:"create"`
		} `json:"operations"`
		PartialFailure bool `json:"partialFailure"`
	}
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v26/customers/1234567890/assetGroupSignals:mutate" {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"results":[{"resourceName":"customers/1234567890/assetGroupSignals/6779714290~11"},{}],
		"partialFailureError":{"message":"policy","details":[{"errors":[{"message":"Search theme violates policy","location":{"fieldPathElements":[{"fieldName":"operations","index":1}]}}]}]}}`))
	})
	made, refused, err := ads.AddSearchThemes(context.Background(), "123-456-7890", "6779714290", []string{"accounting software kenya", "bad theme"})
	if err != nil || len(made) != 1 {
		t.Fatalf("made %v err %v", made, err)
	}
	if !body.PartialFailure || len(body.Operations) != 2 || body.Operations[0].Create.AssetGroup != "customers/1234567890/assetGroups/6779714290" ||
		body.Operations[0].Create.SearchTheme.Text != "accounting software kenya" {
		t.Fatalf("body %+v", body)
	}
	if refused["bad theme"] != "Search theme violates policy" {
		t.Fatalf("refused %v", refused)
	}
}

// The audience signal is a custom segment, an asset-group audience on it, then the signal.
func TestAddAudienceSignalShapes(t *testing.T) {
	var paths []string
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body struct {
			Operations []struct {
				Create map[string]any `json:"create"`
			} `json:"operations"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c := body.Operations[0].Create
		switch {
		case strings.HasSuffix(r.URL.Path, "customAudiences:mutate"):
			members, _ := c["members"].([]any)
			if c["type"] != "AUTO" || len(members) != 2 || members[0].(map[string]any)["memberType"] != "KEYWORD" || members[1].(map[string]any)["url"] != "https://shop.test" {
				t.Errorf("custom audience %v", c)
			}
			_, _ = w.Write([]byte(`{"results":[{"resourceName":"customers/1/customAudiences/5"}]}`))
		case strings.HasSuffix(r.URL.Path, "/audiences:mutate"):
			b, _ := json.Marshal(c)
			if c["scope"] != "ASSET_GROUP" || c["assetGroup"] != "customers/1/assetGroups/77" || !strings.Contains(string(b), `"customAudience":"customers/1/customAudiences/5"`) {
				t.Errorf("audience %s", b)
			}
			_, _ = w.Write([]byte(`{"results":[{"resourceName":"customers/1/audiences/9"}]}`))
		case strings.HasSuffix(r.URL.Path, "assetGroupSignals:mutate"):
			if a, _ := c["audience"].(map[string]any); a["audience"] != "customers/1/audiences/9" {
				t.Errorf("signal %v", c)
			}
			_, _ = w.Write([]byte(`{"results":[{"resourceName":"customers/1/assetGroupSignals/77~3"}]}`))
		}
	})
	sig, err := ads.AddAudienceSignal(context.Background(), "1", "77", AudienceSignal{Name: "MarketFlow audience 77", Keywords: []string{"bookkeeping"}, URLs: []string{"https://shop.test"}})
	if err != nil || sig != "customers/1/assetGroupSignals/77~3" || len(paths) != 3 {
		t.Fatalf("sig %q err %v paths %v", sig, err, paths)
	}
}

func TestThemeOK(t *testing.T) {
	for theme, ok := range map[string]bool{"accounting software kenya": true, "M-Pesa till & paybill": true, "": false,
		"best!!! deal": false, strings.Repeat("a", 81): false, "one two three four five six seven eight nine ten eleven": false,
		"visit https://x.com": false} {
		if ThemeOK(theme) != ok {
			t.Errorf("ThemeOK(%q) != %v", theme, ok)
		}
	}
}
