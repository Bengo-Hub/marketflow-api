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

func TestRecommendationDetailsImpactAndApplyParams(t *testing.T) {
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "googleAds:search") {
			var q struct{ Query string }
			_ = json.Unmarshal(b, &q)
			switch {
			case strings.Contains(q.Query, "recommendation.impact"):
				_, _ = io.WriteString(w, `{"results":[{"recommendation":{"resourceName":"customers/1/recommendations/9","adGroup":"customers/1/adGroups/77",
					"campaignBudget":"customers/1/campaignBudgets/3",
					"impact":{"baseMetrics":{"clicks":100,"conversions":2,"costMicros":"50000000"},"potentialMetrics":{"clicks":140,"conversions":3.5,"costMicros":"65000000"}},
					"campaignBudgetRecommendation":{"currentBudgetAmountMicros":"10000000","recommendedBudgetAmountMicros":"15000000"}}},
					{"recommendation":{"resourceName":"customers/1/recommendations/10","responsiveSearchAdAssetRecommendation":{"currentAd":{"resourceName":"customers/1/ads/55","id":"55"}}}}]}`)
			case strings.Contains(q.Query, "FROM customer"):
				_, _ = io.WriteString(w, `{"results":[{"customer":{"id":"1","optimizationScore":0.974,"optimizationScoreWeight":12.5}}]}`)
			case strings.Contains(q.Query, "FROM campaign"):
				_, _ = io.WriteString(w, `{"results":[{"campaign":{"id":"7","name":"Software","optimizationScore":0.9}},{"campaign":{"id":"8","name":"New"}}]}`)
			case strings.Contains(q.Query, "FROM ad_group_ad"):
				_, _ = io.WriteString(w, `{"results":[{"adGroupAd":{"ad":{"id":"55","responsiveSearchAd":{"headlines":[{"text":"A","pinnedField":"HEADLINE_1"},{"text":"B","pinnedField":"UNSPECIFIED"}],"descriptions":[{"text":"D"}]}}}}]}`)
			}
			return
		}
		writes = append(writes, r.URL.Path+" "+string(b))
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"x"}]}`)
	}))
	defer srv.Close()
	ads := Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "t"}
	ctx := context.Background()
	recs := []Recommendation{{ResourceName: "customers/1/recommendations/9", Type: "CAMPAIGN_BUDGET"}, {ResourceName: "customers/1/recommendations/10", Type: "RESPONSIVE_SEARCH_AD_ASSET"}}
	if err := ads.RecommendationDetails(ctx, "1", recs); err != nil {
		t.Fatal(err)
	}
	b := recs[0]
	if b.AdGroupID != "77" || b.BudgetResource != "customers/1/campaignBudgets/3" || b.CurrentBudgetMicros != 10000000 || b.RecommendedBudgetMicros != 15000000 ||
		b.Impact == nil || b.Impact.Potential.Clicks != 140 || b.Impact.Base.CostMicros != 50000000 || recs[1].AdID != "55" {
		t.Fatalf("%+v %+v", b, recs[1])
	}
	if err := ads.ApplyRecommendationWith(ctx, "1", "customers/1/recommendations/9", map[string]any{"campaignBudget": map[string]any{"newBudgetAmountMicros": "12000000"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(writes[0], `/customers/1/recommendations:apply {"operations":[{"campaignBudget":{"newBudgetAmountMicros":"12000000"},"resourceName":"customers/1/recommendations/9"}]}`) {
		t.Fatalf("%s", writes[0])
	}
	if err := ads.ApplyRecommendationWith(ctx, "1", "customers/2/recommendations/9", nil); err == nil {
		t.Fatal("another account's recommendation was applied")
	}
	acc, ok, camps, err := ads.OptimisationScores(ctx, "1")
	if err != nil || !ok || acc != 0.974 || len(camps) != 1 || camps[0].Score != 0.9 {
		t.Fatalf("%v %v %v %+v", err, ok, acc, camps)
	}
	tx, err := ads.ResponsiveAdTexts(ctx, "1", "55")
	if err != nil || len(tx.Headlines) != 2 || tx.Headlines[0]["pinnedField"] != "HEADLINE_1" || tx.Headlines[1]["pinnedField"] != nil {
		t.Fatalf("%v %+v", err, tx)
	}
	if err := ads.SetResponsiveAdTexts(ctx, "1", "55", tx); err != nil {
		t.Fatal(err)
	}
	if w := writes[len(writes)-1]; !strings.Contains(w, "/customers/1/ads:mutate") || !strings.Contains(w, `"updateMask":"responsive_search_ad.headlines,responsive_search_ad.descriptions"`) {
		t.Fatalf("%s", w)
	}
}
