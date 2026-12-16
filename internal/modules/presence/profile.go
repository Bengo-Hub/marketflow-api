// Package presence is the tenant's one presence across every connected platform (growth plan
// Phase 7, owner 2026-12-08). The presence profile is a view, never a second master copy:
//   - auth-api owns the identity (name, logo, contacts, hours, outlets, google_review_url), read
//     through the shared tenant cache;
//   - MarketFlow owns the brand voice, the connected accounts and the approved bios (tenant
//     metadata presence_bios);
//   - links come from the action-link resolver (platform/actionlink).
//
// Each field says where its value comes from. Each platform has a capability row (push where its
// API allows an edit, guide where it does not), a daily drift check lists what differs, and a push
// is the owner's choice, read back to confirm it landed.
package presence

import (
	"strings"

	sharedcache "github.com/Bengo-Hub/cache"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
)

// Sources of a value.
const (
	SourceAuth       = "auth-api"   // the business's account (SSO), its owner
	SourceMarketFlow = "marketflow" // brand voice and approved bios
	SourceResolver   = "resolver"   // the action-link resolver
)

// Identity is the business's account record from auth-api, as the tenant cache gives it.
type Identity struct {
	Name, LogoURL, Website, Storefront string
	Email, Phone, WhatsApp             string
	Address, City, Country, Timezone   string
	ReviewURL                          string
	UseCases                           []string
	Hours                              sharedcache.OpeningHours
}

// Field is one value and where it comes from; an empty Value means the business has none yet.
type Field struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

// LinkField is a resolved link with its kind.
type LinkField struct {
	URL    string `json:"url"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
}

// Profile is the presence profile.
type Profile struct {
	Name       Field       `json:"name"`
	Logo       Field       `json:"logo"`
	Email      Field       `json:"email"`
	Phone      Field       `json:"phone"`
	WhatsApp   Field       `json:"whatsapp"`
	Address    Field       `json:"address"`
	ReviewURL  Field       `json:"review_url"`
	Voice      Field       `json:"voice"`
	Hours      Field       `json:"hours"` // Value is the canonical text (hours.go)
	Categories []string    `json:"categories"`
	CatSource  string      `json:"categories_source"`
	MainLink   LinkField   `json:"main_link"`
	Links      []LinkField `json:"links"`
	Booking    LinkField   `json:"booking"`
	Bios       Bios        `json:"bios"`

	hours   sharedcache.OpeningHours
	country string
}

// Build makes the profile from its owners. It reads nothing itself.
func Build(t *ent.Tenant, id Identity, voice string, c actionlink.Candidates, bios Bios) Profile {
	auth := func(v string) Field { return Field{Value: strings.TrimSpace(v), Source: SourceAuth} }
	p := Profile{Name: auth(id.Name), Logo: auth(id.LogoURL), Email: auth(id.Email), Phone: auth(id.Phone),
		WhatsApp: auth(id.WhatsApp), ReviewURL: auth(id.ReviewURL),
		Voice: Field{Value: strings.TrimSpace(voice), Source: SourceMarketFlow},
		Hours: Field{Value: HoursText(id.Hours), Source: SourceAuth}, hours: id.Hours, country: id.Country,
		Categories: []string{}, CatSource: SourceAuth, Links: []LinkField{}, Bios: bios}
	if p.Name.Value == "" && t != nil {
		p.Name = Field{Value: t.Name, Source: SourceMarketFlow}
	}
	p.Address = auth(strings.Trim(strings.TrimSpace(id.Address)+", "+strings.TrimSpace(id.City), ", "))
	for _, u := range id.UseCases {
		if u = strings.TrimSpace(strings.ReplaceAll(u, "_", " ")); u != "" {
			p.Categories = append(p.Categories, u)
		}
	}
	for _, l := range actionlink.Chain(c) {
		p.Links = append(p.Links, LinkField{URL: l.URL, Kind: l.Kind, Source: SourceResolver})
	}
	if l := actionlink.Resolve(actionlink.Business, c); l.URL != "" {
		p.MainLink = LinkField{URL: l.URL, Kind: l.Kind, Source: SourceResolver}
	}
	if l := actionlink.Resolve(actionlink.Service, actionlink.Candidates{Booking: c.Booking}); l.Kind == actionlink.KindBooking {
		p.Booking = LinkField{URL: l.URL, Kind: l.Kind, Source: SourceResolver}
	}
	return p
}

// Desired is what the profile wants a platform to show: normal values by field for the drift
// check (Normal), the values as written for a push (Raw), and the opening hours in full.
type Desired struct {
	Values map[string]string
	Raw    map[string]string
	Hours  sharedcache.OpeningHours
}
