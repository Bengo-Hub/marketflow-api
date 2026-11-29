package adcampaigns

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Google's reasons become plain fixes, blocking ones first; an unknown code still shows.
func TestGoogleFixes(t *testing.T) {
	got := googleFixes([]string{"BIDDING_STRATEGY_LEARNING", "BUDGET_CONSTRAINED", "NO_ASSET_GROUPS", "SOMETHING_NEW"})
	if len(got) != 4 || got[0].Code != "NO_ASSET_GROUPS" || got[0].Severity != sevBlocking || got[1].Code != "BUDGET_CONSTRAINED" {
		t.Fatalf("order: %+v", got)
	}
	if got[3].Title != "Something new" || got[3].Fix == "" {
		t.Fatalf("unknown code: %+v", got[3])
	}
	for code, f := range googleReasonFixes {
		if f.Title == "" || f.Fix == "" || f.Severity == "" {
			t.Fatalf("%s has no plain words", code)
		}
	}
}

// The owner's stuck campaign: retention limited to lapsed customers and a Poor asset group.
func TestHealthFixesRetentionOnly(t *testing.T) {
	h := google.CampaignHealth{RetentionTarget: "TARGET_SPECIFIC", AssetGroups: []google.AssetGroupH{{Name: "Software", AdStrength: "POOR"}, {AdStrength: "EXCELLENT"}}}
	got := healthFixes(h, 0)
	if len(got) != 2 || got[0].Code != "RETENTION_ONLY" || got[0].Severity != sevBlocking || got[1].Code != "AD_STRENGTH_POOR" {
		t.Fatalf("fixes: %+v", got)
	}
	if got := healthFixes(google.CampaignHealth{RetentionTarget: "TARGET_ALL"}, 0); len(got) != 1 || got[0].Code != "NO_IMPRESSIONS" {
		t.Fatalf("nothing wrong in the settings, no impressions: %+v", got)
	}
	if got := healthFixes(google.CampaignHealth{}, 10); len(got) != 0 {
		t.Fatalf("serving and nothing wrong: %+v", got)
	}
}
