package creative

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
)

func TestPickDestination(t *testing.T) {
	const f, b, w = "https://mf/f/offer", "https://mf/book/shop", "https://shop.example/?utm_source=google"
	cases := []struct {
		name, mode                     string
		goal                           bool
		funnel, booking, website, want string
	}{
		{"funnel by default", DestFunnel, false, f, b, w, f},
		{"no funnel: booking", DestFunnel, false, "", b, w, b},
		{"no funnel, no booking: empty for the caller's website fallback", DestFunnel, false, "", "", w, ""},
		{"booking setting", DestBooking, false, f, b, w, b},
		{"booking setting, booking off: funnel", DestBooking, false, f, "", w, f},
		{"website setting", DestWebsite, false, f, b, w, w},
		{"website setting, no website: funnel", DestWebsite, false, f, b, "", f},
		{"a booking goal wins", DestWebsite, true, f, b, w, b},
	}
	for _, c := range cases {
		if got := pickDestination(c.mode, c.goal, c.funnel, c.booking, c.website); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestBookingGoalAndOpen(t *testing.T) {
	if !bookingGoal(&ent.CreativeBrief{Objective: "booking"}) || !bookingGoal(&ent.CreativeBrief{Objective: "leads", Metadata: map[string]any{"goal": "booking"}}) ||
		bookingGoal(&ent.CreativeBrief{Objective: "leads"}) {
		t.Fatal("booking goal")
	}
	if !bookingOpen(&ent.Tenant{Slug: "shop"}) || bookingOpen(&ent.Tenant{Slug: "shop", Metadata: map[string]any{"booking_enabled": false}}) || bookingOpen(&ent.Tenant{}) {
		t.Fatal("booking open")
	}
	if tenantWebsite(&ent.Tenant{Metadata: map[string]any{"website": "http://plain.example"}}) != "" {
		t.Fatal("an http website is not an ad destination")
	}
}

func TestBookingURLAndTag(t *testing.T) {
	got := postcaption.BookingURL("https://marketflow.example/", "codevertex", "0123456789ab", "google", "paid")
	if got != "https://marketflow.example/book/codevertex?utm_campaign=ad-01234567&utm_medium=paid&utm_source=google" {
		t.Fatal(got)
	}
	tagged := postcaption.Tag("https://shop.example/offer?ref=1", "0123456789ab", "facebook", "paid")
	if !strings.HasPrefix(tagged, "https://shop.example/offer?") || !strings.Contains(tagged, "ref=1") || !strings.Contains(tagged, "utm_source=facebook") {
		t.Fatal(tagged)
	}
	if postcaption.Tag("http://shop.example", "x", "y", "z") != "" {
		t.Fatal("http tagged")
	}
}
