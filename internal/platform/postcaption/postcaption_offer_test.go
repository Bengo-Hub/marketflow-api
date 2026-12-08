package postcaption

import (
	"strings"
	"testing"
)

// The offer line follows the sign-up link and is never cut; the link stays the sign-up page.
func TestComposeOfferLine(t *testing.T) {
	got := Compose(Parts{Words: strings.Repeat("Coding for kids in Kisumu. ", 200), Link: "https://mf.example/f/kids",
		Offer: "More about it: https://example.com/digitika?category=kids#courses"})
	li, oi := strings.Index(got, "https://mf.example/f/kids"), strings.Index(got, "More about it: https://example.com/digitika")
	if li < 0 || oi < 0 || oi < li {
		t.Fatalf("link then offer, both kept:\n%s", got[len(got)-200:])
	}
	if units(got) > Limit {
		t.Fatalf("over the limit: %d", units(got))
	}
}
