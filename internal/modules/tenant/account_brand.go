package tenant

import (
	"context"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// mirrorBrand keeps the account's logo and colour beside the tenant (shareddefaults.AccountKey), so
// a business without its own inherits them when read. A logo that is not clearly the tenant's own
// is never taken (LogoOwned).
func (s *Syncer) mirrorBrand(ctx context.Context, remote *authTenant) error {
	id, err := uuid.Parse(remote.ID)
	if err != nil {
		return err
	}
	t, err := s.client.Tenant.Get(ctx, id)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil
		}
		return err
	}
	logo := remote.LogoURL
	if !LogoOwnedFor(t, s.platformTenantSlug, logo, remote.Website) {
		logo = ""
	}
	colour, _ := remote.BrandColors["primary"].(string)
	keys := map[string]any{}
	if next, changed := shareddefaults.ReadAccount(t.Metadata).Next(logo, colour); changed {
		keys[shareddefaults.AccountKey] = next
	}
	// The profile's logo follows the account's when it is only an older copy from the account folder
	// (2026-12-05: hadia's lead page showed a broken logo after the account moved its logo to its own
	// website). A logo the owner chose in MarketFlow is never replaced.
	if cur, _ := t.Metadata["logo_url"].(string); logo != "" && cur != logo && accountFolderLogo(t, cur) {
		keys["logo_url"] = logo
	}
	if len(keys) == 0 {
		return nil
	}
	return metastore.SetKeys(ctx, s.client, id, keys)
}

// accountFolderLogo reports a logo link stored in the tenant's own account folder of the media store.
func accountFolderLogo(t *ent.Tenant, u string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(u)), "https://media.codevertexafrica.com/auth/"+t.ID.String()+"/")
}

// LogoOwnedFor is LogoOwned that also takes a logo on the business's own website domain (or a
// subdomain of it), as the account records it.
func LogoOwnedFor(t *ent.Tenant, platformSlug, logo, website string) bool {
	if LogoOwned(t, platformSlug, logo) {
		return true
	}
	lh, wh := hostOf(logo), strings.TrimPrefix(hostOf(website), "www.")
	if lh == "" || wh == "" || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(logo)), "https://") || isCodevertexLogo(logo) {
		return false
	}
	lh = strings.TrimPrefix(lh, "www.")
	return lh == wh || strings.HasSuffix(lh, "."+wh)
}

// hostOf is a link's host, lower case; "" when it has none.
func hostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// LogoOwned reports whether an account logo is clearly this tenant's own: an upload stored under
// the tenant's own id in the media store, or a platform-hosted logo file named after its slug.
// The Codevertex logo belongs to the platform tenant only. Anything else (another domain, a client
// or partner logo, a shared default) is not taken.
func LogoOwned(t *ent.Tenant, platformSlug, logo string) bool {
	return logoWhy(t, logo) != "" && (!isCodevertexLogo(logo) || (platformSlug != "" && t.Slug == platformSlug))
}

// logoWhy says why a logo is the tenant's own, or "" when it cannot tell.
func logoWhy(t *ent.Tenant, logo string) string {
	u := strings.ToLower(strings.TrimSpace(logo))
	if strings.HasPrefix(u, "https://media.codevertexafrica.com/auth/"+t.ID.String()+"/") {
		return "uploaded to this tenant's own account folder"
	}
	const hosted = "https://accounts.codevertexafrica.com/images/logo/"
	if strings.HasPrefix(u, hosted) {
		file := strings.TrimPrefix(u, hosted)
		if i := strings.LastIndexByte(file, '.'); i > 0 {
			file = file[:i]
		}
		if file != "" && file == strings.ToLower(t.Slug) {
			return "platform-hosted logo file named for this tenant's slug"
		}
	}
	return ""
}

func isCodevertexLogo(u string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(u)), "/images/logo/codevertex.png")
}
