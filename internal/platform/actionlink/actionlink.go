// Package actionlink is the one place MarketFlow picks the link a person acts on (growth plan
// Phase 4, owner 2026-12-06 and 2026-12-08). Every surface that shows a business's link (the
// presence profile, the Facebook Page website, the Business Profile website, guides for Instagram
// and TikTok) asks Resolve, so they never disagree:
//
//   - a service goes to the booking page;
//   - a product goes to its own detail page;
//   - then the business's own website (auth-api owns it), then its storefront, then its newest
//     published lead page (funnel), then its MarketFlow profile page /p/{slug}.
//
// The website sits before the storefront because a business's own site is the address it chose
// for itself (owner, 2026-12-07, marketingos.PublicLink). Paid ads keep their own setting
// (creative.Destination, ads.destination): that is the owner's choice per ad, not this chain.
package actionlink

import (
	"net/url"
	"strings"
)

// Subject is what the link is for.
type Subject string

// Subjects.
const (
	Business Subject = ""        // the business as a whole
	Service  Subject = "service" // something booked (a call, an appointment)
	Product  Subject = "product" // something bought
)

// Kinds of link, in the order of the chain.
const (
	KindBooking    = "booking"
	KindProduct    = "product"
	KindWebsite    = "website"
	KindStorefront = "storefront"
	KindFunnel     = "funnel"
	KindProfile    = "profile"
)

// Candidates are the links a business has. Empty means it has none of that kind. Callers fill
// them from the owners: auth-api (website, storefront), MarketFlow (booking, funnel, profile) and
// inventory (a product's page).
type Candidates struct {
	Booking     string
	ProductPage string
	Website     string
	Storefront  string
	Funnel      string
	Profile     string
	// Forever puts the MarketFlow profile page first. Automatic replies set it: a Forever
	// distributor's replies always send its page (owner, 2026-12-08). The Page website and the
	// presence profile keep the website first (owner, 2026-12-07).
	Forever bool
}

// Link is a resolved link and its kind; a zero Link means there is none.
type Link struct {
	URL  string `json:"url"`
	Kind string `json:"kind"`
}

// Resolve picks the link for the subject: its own link first (a service's booking page, a
// product's detail page), then the business chain.
func Resolve(subject Subject, c Candidates) Link {
	switch subject {
	case Service:
		if u := Web(c.Booking); u != "" {
			return Link{URL: u, Kind: KindBooking}
		}
	case Product:
		if u := Web(c.ProductPage); u != "" {
			return Link{URL: u, Kind: KindProduct}
		}
	}
	chain := Chain(c)
	if len(chain) == 0 {
		return Link{}
	}
	return chain[0]
}

// Chain lists every usable business link in the order of the chain (website, storefront,
// funnel, profile), so a page can show all of them with the first one marked as the main link.
func Chain(c Candidates) []Link {
	var out []Link
	order := []Link{{c.Website, KindWebsite}, {c.Storefront, KindStorefront}, {c.Funnel, KindFunnel}, {c.Profile, KindProfile}}
	if c.Forever {
		order = []Link{{c.Profile, KindProfile}, {c.Website, KindWebsite}, {c.Storefront, KindStorefront}, {c.Funnel, KindFunnel}}
	}
	for _, l := range order {
		if u := Web(l.URL); u != "" {
			out = append(out, Link{URL: u, Kind: l.Kind})
		}
	}
	return out
}

// Web is raw as an absolute https link (a bare "example.com" gets https://, http becomes https),
// or "" when it is not a public web address.
func Web(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || !strings.Contains(u.Host, ".") {
		return ""
	}
	if u.Scheme == "http" {
		u.Scheme = "https"
	}
	if u.Scheme != "https" {
		return ""
	}
	return u.String()
}
