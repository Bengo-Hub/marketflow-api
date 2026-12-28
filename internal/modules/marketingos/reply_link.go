package marketingos

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
)

// The link an automatic reply or a follow-up sends as {{profile_link}} (owner, 2026-12-08: the
// inbox answer sent Codevertex's ordering page although it has a website, and a business that does
// not sell online must never get a shop link):
//  1. a Forever (FBO) business: always its MarketFlow page /p/{distributor id}, which the public
//     page resolves by distributor id;
//  2. the business's own website (auth-api's, else the profile's);
//  3. its storefront, only when the business sells: one of its use cases is a selling one
//     (SellingUseCases) and auth-api has a storefront on the account;
//  4. else "" and the caller sends the booking link.

// SellingUseCases are auth-api use cases whose customers order or buy online, so a storefront link
// fits.
var SellingUseCases = map[string]bool{
	"retail": true, "hospitality": true, "quick_service": true, "pharmacy": true,
	"gift_registry": true, "services": true,
}

// Sources of a reply link beyond PublicLink's.
const LinkNone = "none"

// ReplyLink answers the link and where it came from. An unreadable account record falls back to
// what MarketFlow holds (the FBO page, the profile website), never to a storefront it cannot check.
func (s *Service) ReplyLink(ctx context.Context, tenantID uuid.UUID, portalBase string) (link, source string) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return "", LinkNone
	}
	var a AccountFacts
	if s.accountFacts != nil {
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		a, _ = s.accountFacts(actx, t.Slug)
		cancel()
	}
	// The one resolver (platform/actionlink), with the reply's own rule: a storefront only for a
	// business that sells. No funnel here: an automatic answer points to the business itself.
	c := actionlink.Candidates{Website: websiteOf(t, a), Profile: actionlink.ProfileURL(portalBase, t), Forever: actionlink.Forever(t)}
	if sells(a.UseCases) && (s.storefrontOK == nil || s.storefrontOK(ctx, tenantID)) {
		c.Storefront = a.Storefront
	}
	switch l := actionlink.Resolve(actionlink.Business, c); l.Kind {
	case actionlink.KindProfile:
		return l.URL, LinkFBOPage
	case actionlink.KindWebsite:
		return l.URL, LinkWebsite
	case actionlink.KindStorefront:
		return l.URL, LinkStorefront
	}
	return "", LinkNone
}

func sells(useCases []string) bool {
	for _, u := range useCases {
		if SellingUseCases[strings.ToLower(strings.TrimSpace(u))] {
			return true
		}
	}
	return false
}

// HeadOfficeCity is the city of the business's head office (auth-api outlets), or "" when the
// account has none or auth-api cannot be read. The boost review uses it to suggest showing a local
// business's ad near it.
func (s *Service) HeadOfficeCity(ctx context.Context, tenantID uuid.UUID) string {
	if s.accountFacts == nil {
		return ""
	}
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return ""
	}
	actx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	a, err := s.accountFacts(actx, t.Slug)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(a.City)
}

// BusinessTown is the town the business works from, for ads near it: the head office outlet's city
// (auth-api owns outlets), else the profile's own city, else the town named in its address. "" when
// none is known. Until 2026-12-28 only the outlet was read, so a business that filled in its
// MarketFlow profile alone saw no town in the ad forms.
func (s *Service) BusinessTown(ctx context.Context, tenantID uuid.UUID) string {
	if c := s.HeadOfficeCity(ctx, tenantID); c != "" {
		return c
	}
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return ""
	}
	if c, _ := t.Metadata["business_city"].(string); strings.TrimSpace(c) != "" {
		return townName(c)
	}
	if c := townOf(s.HeadOfficeAddress(ctx, tenantID)); c != "" {
		return c
	}
	addr, _ := t.Metadata["business_address"].(string)
	return townOf(addr)
}

// notATown are the words and countries that end an address without being its town.
var notATown = map[string]bool{"kenya": true, "uganda": true, "tanzania": true, "rwanda": true, "nigeria": true, "ghana": true, "south africa": true,
	"east africa": true, "africa": true, "cbd": true, "town": true, "city": true}

// townOf is the town an address ends with: "Reinsurance Plaza, 4th floor, Nairobi CBD" is Nairobi.
// Parts with a number (a floor, a box, a road number) are never a town, and an address of one part
// is a street or a building, so it answers "".
func townOf(address string) string {
	parts := strings.FieldsFunc(address, func(r rune) bool { return r == ',' || r == '\n' || r == ';' })
	for i := len(parts) - 1; i > 0; i-- {
		p := townName(parts[i])
		if p == "" || notATown[strings.ToLower(p)] || strings.ContainsAny(p, "0123456789") {
			continue
		}
		return p
	}
	return ""
}

// townName drops what people add to a town's name: "Nairobi CBD", "Kisumu City", "Thika Town".
func townName(s string) string {
	words := strings.Fields(strings.Trim(strings.TrimSpace(s), ".-"))
	for len(words) > 1 {
		switch strings.ToLower(words[len(words)-1]) {
		case "cbd", "city", "town", "centre", "center", "county", "municipality":
			words = words[:len(words)-1]
			continue
		}
		break
	}
	return strings.Join(words, " ")
}

// HeadOfficeAddress is the head office's street address and city on one line (auth-api outlets),
// or "". A boost uses it as the ad's description when the owner gave none.
func (s *Service) HeadOfficeAddress(ctx context.Context, tenantID uuid.UUID) string {
	if s.accountFacts == nil {
		return ""
	}
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return ""
	}
	actx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	a, err := s.accountFacts(actx, t.Slug)
	if err != nil {
		return ""
	}
	addr, city := strings.TrimSpace(a.Address), strings.TrimSpace(a.City)
	if addr != "" && city != "" && !strings.Contains(strings.ToLower(addr), strings.ToLower(city)) {
		return addr + ", " + city
	}
	if addr != "" {
		return addr
	}
	return city
}

// WithStorefrontCheck sets the check a storefront link must pass in automatic replies (owner,
// 2026-12-08: never send a shop link to a business that does not sell online): the plan has
// online ordering and the business has items for sale.
func (s *Service) WithStorefrontCheck(ok func(ctx context.Context, tenantID uuid.UUID) bool) *Service {
	s.storefrontOK = ok
	return s
}
