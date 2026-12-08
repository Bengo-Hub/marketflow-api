package marketingos

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
)

// A business's one public link (owner, 2026-12-07: "Set my Page website" gave Codevertex its
// MarketFlow /p/ page, which only Forever distributors use). It is the action-link resolver's
// business chain (actionlink.Resolve, growth plan Phase 4):
//  1. the business's own website: auth-api's (auth owns it), else the profile's socials website;
//  2. else its storefront (auth-api's storefront URL);
//  3. else its newest published lead page (when the funnel lookup is wired);
//  4. else, for a Forever Living (FBO) tenant only, its MarketFlow page /p/{slug}.
//
// BusinessFacts reads the website in the same order (websiteOf), so the assistant, the posters and
// the Page link never disagree.

// Sources of a public link.
const (
	LinkWebsite    = actionlink.KindWebsite
	LinkStorefront = actionlink.KindStorefront
	LinkFunnel     = actionlink.KindFunnel
	LinkFBOPage    = "fbo_page"
)

// ErrNoPublicLink is a business with no website, storefront or lead page that is not a Forever
// tenant.
var ErrNoPublicLink = errors.New("the business has no website or storefront yet")

// websiteOf is the business's own website: auth-api's, else the profile's socials website.
func websiteOf(t *ent.Tenant, a AccountFacts) string {
	profile := ""
	if socials, ok := t.Metadata["socials"].(map[string]any); ok {
		profile, _ = socials["website"].(string)
	}
	return firstNonEmpty(a.Website, profile)
}

// WithFunnelLink lets PublicLink fall to the business's newest published lead page.
func (s *Service) WithFunnelLink(f func(ctx context.Context, t *ent.Tenant, portalBase string) string) *Service {
	s.funnelLink = f
	return s
}

// PublicLink answers the business's public link and where it came from. portalBase is MarketFlow's
// public address, for the lead page and the FBO page. An unreadable account record (auth-api down)
// is an error, never a quiet fall to a weaker link.
func (s *Service) PublicLink(ctx context.Context, tenantID uuid.UUID, portalBase string) (link, source string, err error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return "", "", err
	}
	var a AccountFacts
	if s.accountFacts != nil {
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		a, err = s.accountFacts(actx, t.Slug)
		cancel()
		if err != nil {
			return "", "", err
		}
	}
	c := actionlink.Candidates{Website: actionlink.Website(t, a.Website), Storefront: a.Storefront,
		Profile: actionlink.ProfileURL(portalBase, t)}
	if s.funnelLink != nil {
		c.Funnel = s.funnelLink(ctx, t, portalBase)
	}
	l := actionlink.Resolve(actionlink.Business, c)
	switch l.Kind {
	case "":
		return "", "", ErrNoPublicLink
	case actionlink.KindProfile:
		return l.URL, LinkFBOPage, nil
	}
	return l.URL, l.Kind, nil
}

// webLink is raw as an absolute https link (actionlink.Web).
func webLink(raw string) string { return actionlink.Web(raw) }
