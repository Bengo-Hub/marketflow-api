package actionlink

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestResolveOrder(t *testing.T) {
	all := Candidates{Booking: "https://app.example.com/book/acme", ProductPage: "https://shop.example.com/p/1",
		Website: "acme.example.com", Storefront: "https://shop.example.com", Funnel: "https://app.example.com/f/offer",
		Profile: "https://app.example.com/p/acme"}
	cases := []struct {
		name    string
		subject Subject
		c       Candidates
		want    Link
	}{
		{"a service goes to booking", Service, all, Link{"https://app.example.com/book/acme", KindBooking}},
		{"a product goes to its page", Product, all, Link{"https://shop.example.com/p/1", KindProduct}},
		{"the business goes to its website", Business, all, Link{"https://acme.example.com", KindWebsite}},
		{"a service without booking falls to the chain", Service, Candidates{Storefront: "shop.example.com"}, Link{"https://shop.example.com", KindStorefront}},
		{"a product without a page goes to the storefront", Product, Candidates{Storefront: "https://shop.example.com", Funnel: "https://x.example.com/f/a"}, Link{"https://shop.example.com", KindStorefront}},
		{"then the funnel", Business, Candidates{Funnel: "https://x.example.com/f/a", Profile: "https://x.example.com/p/a"}, Link{"https://x.example.com/f/a", KindFunnel}},
		{"then the profile page", Business, Candidates{Profile: "https://x.example.com/p/a"}, Link{"https://x.example.com/p/a", KindProfile}},
		{"nothing usable", Product, Candidates{ProductPage: "javascript:alert(1)", Website: "localhost"}, Link{}},
	}
	for _, c := range cases {
		if got := Resolve(c.subject, c.c); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
	if n := len(Chain(all)); n != 4 {
		t.Errorf("chain has %d links, want 4 (website, storefront, funnel, profile)", n)
	}
}

func TestWeb(t *testing.T) {
	for in, want := range map[string]string{
		"codevertexafrica.com":        "https://codevertexafrica.com",
		"http://shop.example.co.ke/a": "https://shop.example.co.ke/a",
		" https://x.example/ ":        "https://x.example/",
		"localhost":                   "",
		"ftp://files.example.com":     "",
		"":                            "",
		"javascript:alert(1)":         "",
	} {
		if got := Web(in); got != want {
			t.Errorf("Web(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTenantCandidates(t *testing.T) {
	plain := &ent.Tenant{Slug: "acme", Metadata: map[string]any{"socials": map[string]any{"website": "acme.example.com"}}}
	if got := BookingURL("https://app.example.com/", plain); got != "https://app.example.com/book/acme" {
		t.Errorf("booking %q", got)
	}
	off := &ent.Tenant{Slug: "acme", Metadata: map[string]any{"booking_enabled": false}}
	if got := BookingURL("https://app.example.com", off); got != "" {
		t.Errorf("a closed booking page gave %q", got)
	}
	if got := ProfileURL("https://app.example.com", plain); got != "" {
		t.Errorf("a business that is not a Forever distributor got a profile page %q", got)
	}
	if got := Website(plain, ""); got != "https://acme.example.com" {
		t.Errorf("profile website %q", got)
	}
	if got := Website(plain, "https://own.example.com"); got != "https://own.example.com" {
		t.Errorf("auth-api's website must win, got %q", got)
	}
}

// A Forever distributor's page leads, even with a website (owner, 2026-12-08).
func TestForeverPageLeads(t *testing.T) {
	c := Candidates{Website: "https://jane.example.com", Profile: "https://mf.example/p/254000123", Forever: true}
	if l := Resolve(Business, c); l.Kind != KindProfile || l.URL != "https://mf.example/p/254000123" {
		t.Fatalf("got %+v", l)
	}
	c.Forever = false
	if l := Resolve(Business, c); l.Kind != KindWebsite {
		t.Fatalf("everyone else gets the website first: %+v", l)
	}
}
