package integrations

import (
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Only verified properties are kept, each named as a person reads it, and the token goes with each.
func TestSearchConsoleAccountsKeepsVerifiedOnly(t *testing.T) {
	sites := []google.SCSite{
		{URL: "sc-domain:example.com", Permission: "siteOwner"},
		{URL: "https://shop.example.com/", Permission: "siteFullUser"},
		{URL: "https://other.com/", Permission: "siteUnverifiedUser"},
		{URL: " ", Permission: "siteOwner"},
		{URL: "sc-creator-profile:youtube.com/channel/abc", Permission: "siteOwner"},
	}
	tok := google.Token{Access: "a", Refresh: "r", ExpiresIn: time.Hour, Scopes: []string{google.ScopeSearchConsole}}
	got := searchConsoleAccounts(sites, tok, time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	if len(got) != 2 {
		t.Fatalf("kept %d, want 2: %+v", len(got), got)
	}
	if got[0].DisplayName != "example.com" || got[1].DisplayName != "shop.example.com" {
		t.Fatalf("labels %q %q", got[0].DisplayName, got[1].DisplayName)
	}
	if got[0].Type != AccountSearchConsoleSite || got[0].Platform != PlatformGoogle || got[0].Refresh != "r" || got[0].ExternalID != "sc-domain:example.com" {
		t.Fatalf("row %+v", got[0])
	}
}

// Disconnecting Search Console touches only its own rows, on the Google platform.
func TestSearchConsoleDisconnectScope(t *testing.T) {
	if providerPlatforms[providerSearchConsole] != PlatformGoogle {
		t.Fatal("search console is not a Google provider")
	}
	types := providerAccountTypes[providerSearchConsole]
	if len(types) != 1 || types[0] != AccountSearchConsoleSite {
		t.Fatalf("types %v", types)
	}
}

// A connected property shows on the Search Console card, and the Business Profile row on the
// Business Profile card (MarketFlow holds that connection since 2026-12-20).
func TestSearchConsoleAccountsShowOnTheirCard(t *testing.T) {
	sc := &ent.ConnectedAccount{Platform: PlatformGoogle, AccountType: AccountSearchConsoleSite}
	bp := &ent.ConnectedAccount{Platform: PlatformGoogle, AccountType: "google_business_location"}
	if providerOf(sc) != providerSearchConsole || providerOf(bp) != providerGoogleBusiness {
		t.Fatalf("%q %q", providerOf(sc), providerOf(bp))
	}
}
