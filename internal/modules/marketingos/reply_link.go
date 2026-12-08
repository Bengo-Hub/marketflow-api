package marketingos

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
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
	base := strings.TrimRight(strings.TrimSpace(portalBase), "/")
	if shareddefaults.IsFLP(t) && base != "" {
		id := t.Slug
		if t.FboDistribID != nil && strings.TrimSpace(*t.FboDistribID) != "" {
			id = strings.TrimSpace(*t.FboDistribID)
		}
		if id != "" {
			return base + "/p/" + url.PathEscape(id), LinkFBOPage
		}
	}
	var a AccountFacts
	if s.accountFacts != nil {
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		a, _ = s.accountFacts(actx, t.Slug)
		cancel()
	}
	if w := webLink(websiteOf(t, a)); w != "" {
		return w, LinkWebsite
	}
	if sells(a.UseCases) {
		if w := webLink(a.Storefront); w != "" {
			return w, LinkStorefront
		}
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
