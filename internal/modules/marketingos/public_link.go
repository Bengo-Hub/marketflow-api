package marketingos

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// A business's one public link (owner, 2026-12-07: "Set my Page website" gave Codevertex its
// MarketFlow /p/ page, which only Forever distributors use). In order:
//  1. the business's own website: auth-api's (auth owns it), else the profile's socials website;
//  2. else its storefront (auth-api's storefront URL);
//  3. else, for a Forever Living (FBO) tenant only, its MarketFlow page /p/{slug}.
//
// BusinessFacts reads the website in the same order (websiteOf), so the assistant, the posters and
// the Page link never disagree.

// Sources of a public link.
const (
	LinkWebsite    = "website"
	LinkStorefront = "storefront"
	LinkFBOPage    = "fbo_page"
)

// ErrNoPublicLink is a business with no website or storefront that is not a Forever tenant.
var ErrNoPublicLink = errors.New("the business has no website or storefront yet")

// websiteOf is the business's own website: auth-api's, else the profile's socials website.
func websiteOf(t *ent.Tenant, a AccountFacts) string {
	profile := ""
	if socials, ok := t.Metadata["socials"].(map[string]any); ok {
		profile, _ = socials["website"].(string)
	}
	return firstNonEmpty(a.Website, profile)
}

// PublicLink answers the business's public link and where it came from. portalBase is MarketFlow's
// public address, for the FBO page. An unreadable account record (auth-api down) is an error, never
// a quiet fall to a weaker link.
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
	if w := webLink(websiteOf(t, a)); w != "" {
		return w, LinkWebsite, nil
	}
	if w := webLink(a.Storefront); w != "" {
		return w, LinkStorefront, nil
	}
	base := strings.TrimRight(strings.TrimSpace(portalBase), "/")
	if shareddefaults.IsFLP(t) && base != "" && t.Slug != "" {
		return base + "/p/" + url.PathEscape(t.Slug), LinkFBOPage, nil
	}
	return "", "", ErrNoPublicLink
}

// webLink is raw as an absolute https link (a bare "example.com" gets https://), or "" when it is
// not a public web address.
func webLink(raw string) string {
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
