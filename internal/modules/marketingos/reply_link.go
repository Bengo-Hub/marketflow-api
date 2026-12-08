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
