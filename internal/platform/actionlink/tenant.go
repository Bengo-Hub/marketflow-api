package actionlink

import (
	"context"
	"net/url"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// The MarketFlow side of the candidates: the booking page, the newest lead page and the profile
// page, all on the portal (marketflow-ui). auth-api's website and storefront come from its record.

// BookingOpen reports a business whose booking page is on (not switched off in its profile).
func BookingOpen(t *ent.Tenant) bool {
	if t == nil || t.Slug == "" {
		return false
	}
	on, set := t.Metadata["booking_enabled"].(bool)
	return !set || on
}

// BookingURL is the business's booking page (/book/{slug}), "" when it is off or there is no portal.
func BookingURL(portal string, t *ent.Tenant) string {
	portal = strings.TrimRight(strings.TrimSpace(portal), "/")
	if portal == "" || !BookingOpen(t) {
		return ""
	}
	return portal + "/book/" + url.PathEscape(t.Slug)
}

// ProfileURL is the business's MarketFlow page (/p/{slug}). Only Forever distributors have one
// (owner, 2026-11-03); anyone else's /p link redirects away, so it is "" for them.
func ProfileURL(portal string, t *ent.Tenant) string {
	portal = strings.TrimRight(strings.TrimSpace(portal), "/")
	if portal == "" || t == nil || t.Slug == "" || !shareddefaults.IsFLP(t) {
		return ""
	}
	// Built with the distributor id when the business has one (owner, 2026-12-08); /p resolves
	// either, so links made with the slug keep working.
	id := t.Slug
	if t.FboDistribID != nil && strings.TrimSpace(*t.FboDistribID) != "" {
		id = strings.TrimSpace(*t.FboDistribID)
	}
	return portal + "/p/" + url.PathEscape(id)
}

// Forever reports a Forever distributor, whose profile page leads the chain (Candidates.Forever).
func Forever(t *ent.Tenant) bool { return shareddefaults.IsFLP(t) }

// NewestFunnel is the tenant's newest published lead page (/f/{slug}), "" without one.
func NewestFunnel(ctx context.Context, db *ent.Client, t *ent.Tenant, portal string) string {
	portal = strings.TrimRight(strings.TrimSpace(portal), "/")
	if portal == "" || db == nil || t == nil {
		return ""
	}
	f, err := db.Funnel.Query().Where(funnel.TenantID(t.ID), funnel.StatusEQ("published")).
		Order(ent.Desc(funnel.FieldUpdatedAt)).First(ctx)
	if err != nil || f.Slug == "" {
		return ""
	}
	return portal + "/f/" + url.PathEscape(f.Slug)
}

// Website is the business's own website: auth-api's, else the one typed on the profile's socials.
func Website(t *ent.Tenant, authWebsite string) string {
	if u := Web(authWebsite); u != "" {
		return u
	}
	if t == nil {
		return ""
	}
	if socials, ok := t.Metadata["socials"].(map[string]any); ok {
		s, _ := socials["website"].(string)
		return Web(s)
	}
	return ""
}
