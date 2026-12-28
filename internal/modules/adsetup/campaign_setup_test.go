package adsetup

import (
	"strings"
	"testing"
)

func setupByKey(items []Item) map[string]Item {
	out := map[string]Item{}
	for _, it := range items {
		out[it.Key] = it
	}
	return out
}

// Everything in place: every item is done and has no fix link.
func TestCampaignSetupAllDone(t *testing.T) {
	yes, logos := true, 2
	items := campaignSetup(campaignSetupIn{Slug: "hadia", CustomerID: "4633857215", Campaign: "/hadia/campaigns/live/google/acc/7",
		LeadPage: "https://app.example/f/hadia/registry", GroupURLs: []string{"https://app.example/f/hadia/registry/?utm_source=google"},
		BookingURL: "https://app.example/book/hadia", Sitelinks: []string{"https://www.app.example/book/hadia?utm=x"},
		LeadForm: &yes, LeadAction: "customers/1/conversionActions/2", Logos: &logos, Privacy: "https://hadia.example/privacy", Cfg: defaults()})
	if len(items) != 6 {
		t.Fatalf("six items: %d", len(items))
	}
	for _, it := range items {
		if it.Status != StatusOK || it.Link != nil {
			t.Fatalf("%s should be done: %+v", it.Key, it)
		}
	}
}

// Each missing item says what is missing and links to the exact page; an unread one is unknown.
func TestCampaignSetupMissing(t *testing.T) {
	no := false
	in := campaignSetupIn{Slug: "hadia", CustomerID: "4633857215", Campaign: "/hadia/campaigns/live/google/acc/7",
		LeadPage: "https://app.example/f/hadia/registry", GroupURLs: []string{"https://hadia.example/"},
		BookingURL: "https://app.example/book/hadia", LeadForm: &no, Cfg: defaults()}
	got := setupByKey(campaignSetup(in))
	want := map[string]string{
		"campaign.lead_page":   "/hadia/campaigns/live/google/acc/7#improvements",
		"campaign.booking":     "https://ads.google.com/aw/assetreport/associations",
		"campaign.lead_form":   "/hadia/campaigns/live/google/acc/7#improvements",
		"campaign.conversions": "/hadia/settings/integrations",
		"campaign.privacy":     "/hadia/settings/profile",
	}
	for key, link := range want {
		it := got[key]
		if it.Status != StatusAction || it.Link == nil || !strings.HasPrefix(it.Link.URL, link) {
			t.Fatalf("%s: %+v", key, it)
		}
	}
	if !strings.Contains(got["campaign.lead_page"].Detail, "https://hadia.example/") {
		t.Fatal("the lead page item names where clicks go now")
	}
	if got["campaign.logo"].Status != StatusUnknown {
		t.Fatal("an unread logo count is unknown, never missing")
	}

	// No link on the groups at all: the clicks go to the Business Profile, and the improvements hold
	// the steps (profileStep).
	in.GroupURLs = nil
	if it := setupByKey(campaignSetup(in))["campaign.lead_page"]; it.Link == nil || !strings.HasSuffix(it.Link.URL, "#improvements") ||
		!strings.Contains(it.Detail, "Business Profile") {
		t.Fatalf("no link: %+v", it)
	}
	// No lead page published: publish one first.
	in.LeadPage = ""
	if it := setupByKey(campaignSetup(in))["campaign.lead_page"]; it.Link == nil || it.Link.URL != "/hadia/funnels" {
		t.Fatalf("no lead page: %+v", it)
	}
	// Booking off: nothing to do.
	in.BookingURL = ""
	if it := setupByKey(campaignSetup(in))["campaign.booking"]; it.Status != StatusInfo {
		t.Fatalf("booking off: %+v", it)
	}
}
