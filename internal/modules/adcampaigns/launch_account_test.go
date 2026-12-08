package adcampaigns

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A boost record not yet in Meta's list carries the ad account it launched on and the platform
// key, so Delete on Meta is offered; other records stay as they are.
func TestLinkLaunchAccount(t *testing.T) {
	acc := "0b0c7e0e-1111-4222-8333-444455556666"
	c := &ent.Campaign{Metadata: map[string]any{"launch": map[string]any{"plan": map[string]any{"ad_account_connected_id": acc}}}}
	r := Row{Key: "marketflow:x", Platform: Meta, ExternalID: "1202"}
	linkLaunchAccount(&r, c)
	if r.AccountID != acc || r.Key != "meta:"+acc+":1202" {
		t.Fatalf("row %+v", r)
	}

	for _, r := range []Row{
		{Key: "marketflow:x", Platform: Meta},                    // not launched yet
		{Key: "marketflow:x", Platform: Google, ExternalID: "9"}, // not a Meta boost
	} {
		linkLaunchAccount(&r, c)
		if r.AccountID != "" || r.Key != "marketflow:x" {
			t.Fatalf("changed %+v", r)
		}
	}
	bad := Row{Key: "marketflow:x", Platform: Meta, ExternalID: "1202"}
	linkLaunchAccount(&bad, &ent.Campaign{Metadata: map[string]any{"launch": map[string]any{"plan": map[string]any{"ad_account_connected_id": "nope"}}}})
	if bad.AccountID != "" {
		t.Fatal("a bad account id must be ignored")
	}
}
