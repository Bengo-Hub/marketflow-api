package google

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// CampaignHealth reads the retention target and each asset group's ad strength; one failing
// read still returns the other.
func TestCampaignHealth(t *testing.T) {
	ads := fakeAds(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.Contains(body.Query, "FROM campaign_goal_config"):
			if !strings.Contains(body.Query, "'customers/2018958413/campaigns/77'") {
				t.Errorf("query %s", body.Query)
			}
			_, _ = w.Write([]byte(`{"results":[{"campaignGoalConfig":{"goalType":"CUSTOMER_RETENTION","campaignRetentionSettings":{"targetOption":"TARGET_SPECIFIC"}}}]}`))
		case strings.Contains(body.Query, "FROM asset_group"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad"}}`))
		}
	})
	h, err := ads.CampaignHealth(context.Background(), "201-895-8413", "77")
	if err != nil || h.RetentionTarget != "TARGET_SPECIFIC" || len(h.AssetGroups) != 0 {
		t.Fatalf("health %+v err %v", h, err)
	}
	if _, err := ads.CampaignHealth(context.Background(), "1", "x' OR 1=1"); err == nil {
		t.Fatal("a campaign id that is not digits must be refused")
	}
}
