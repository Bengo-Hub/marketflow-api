package brandimages

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// What the Studio's picture picker needs from this package (owner, 2026-12-03: no owner ever
// pastes photo links). The website reader and its filters are the import's own (pick.go,
// robots.go); nothing here is a second scraper, and nothing read here is stored.

// SiteAddresses returns the tenant's own website and storefront as https addresses, best first,
// or ErrNoSite when it has none (or website imports are off).
func (s *Service) SiteAddresses(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	if s.siteLookup == nil {
		return nil, ErrNoSite
	}
	sites, err := s.siteLookup(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := joinPages(nil, sites)
	if len(out) == 0 {
		return nil, ErrNoSite
	}
	return out, nil
}

// ReadPictures reads the given pages (and, with inner, the site's own inner pages they link to)
// and returns the pictures that show the business, best first, without storing any. robots.txt is
// obeyed and every page read is bounded by ctx; ErrSiteUnreadable when no page could be read.
func (s *Service) ReadPictures(ctx context.Context, tenantID uuid.UUID, pages []string, inner bool) ([]Pick, error) {
	if s.web == nil {
		return nil, ErrNoSite
	}
	pages = joinPages(nil, pages)
	if len(pages) == 0 {
		return nil, ErrNoSite
	}
	names := Names{}
	if s.db != nil {
		if t, err := s.db.Tenant.Get(ctx, tenantID); err == nil {
			names = s.businessNames(ctx, t.ID, t.Name)
		}
	}
	picks, read, why := s.sitePictures(ctx, pages, names, map[string]int{}, inner)
	if read == 0 {
		return nil, fmt.Errorf("%w: %s", ErrSiteUnreadable, why)
	}
	return picks, nil
}

// joinPages normalises each address to https and keeps the first of any repeat, a before b.
func joinPages(a, b []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range [][]string{a, b} {
		for _, p := range list {
			if u := normaliseHTTPS(strings.TrimSpace(p), nil); u != "" && !seen[u] {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	return out
}

// errNotBrandLink is a link that is not one of the tenant's own brand pictures.
var errNotBrandLink = errors.New("not a brand picture link")

// KeyInLink returns the brand image key a signed link of the tenant's own brand picture points
// at, so a picture the owner chose in the picker is kept by its key (links expire, keys do not).
// "" for any other link, including another tenant's picture.
func KeyInLink(link string, tenantID uuid.UUID) string {
	key, err := keyInLink(link, tenantID)
	if err != nil {
		return ""
	}
	return key
}

func keyInLink(link string, tenantID uuid.UUID) (string, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Path == "" {
		return "", errNotBrandLink
	}
	p, err := url.PathUnescape(u.EscapedPath())
	if err != nil {
		p = u.Path
	}
	prefix := Prefix(tenantID)
	i := strings.Index(p, prefix)
	if i < 0 {
		return "", errNotBrandLink
	}
	key := p[i:]
	if !Owned(key, tenantID) || len(key) == len(prefix) {
		return "", errNotBrandLink
	}
	return key, nil
}
