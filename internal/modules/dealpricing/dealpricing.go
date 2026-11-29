// Package dealpricing builds what a deal's amount links to, once, for both the API and the worker:
// the offering picker (inventory items, POS promotions, the website catalogue for the platform
// tenant, every tenant's own offers) and, for the platform tenant, subscriptions-api's plans and
// credit bundles, converted to the deal's currency. The worker's hourly deal repair uses the same
// sources, so a deal it makes is prefilled like one made by the API (owner, 2026-11-29).
package dealpricing

import (
	sharedcache "github.com/Bengo-Hub/cache"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/deals"
	"github.com/bengobox/marketflow-api/internal/modules/onboarding"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

// Options are the service addresses and keys the sources read.
type Options struct {
	InventoryURL   string
	POSURL         string
	InternalKey    string
	PlatformTenant string
	// Website is codevertex-website's catalogue reader (nil leaves the website out).
	Website *onboarding.WebsiteCatalog
	// Brand reads each tenant's own offers (public profile and brand context); nil leaves them out.
	Brand onboarding.BrandStore
}

// Offerings is the offering picker every deal, ad and brief reads.
func Offerings(db *ent.Client, o Options, logger *zap.Logger) *creative.Offerings {
	off := creative.NewOfferings(o.InventoryURL, o.InternalKey, logger)
	if o.POSURL != "" {
		off = off.WithPromotions(o.POSURL)
	}
	if o.Website != nil {
		off = off.WithSource(onboarding.WebsiteOfferings(db, o.Website, o.PlatformTenant))
	}
	if o.Brand != nil {
		off = off.WithSource(onboarding.BrandOfferings(db, o.Brand))
	}
	return off
}

// NewWebsite is the cached codevertex-website catalogue reader.
func NewWebsite(baseURL string, cache *sharedcache.Aside) *onboarding.WebsiteCatalog {
	return onboarding.NewWebsiteCatalog(baseURL, cache)
}

// Wire gives the deal service its price sources and currency converter.
func Wire(ds *deals.Service, db *ent.Client, off *creative.Offerings, subs *subscriptions.Client, platformTenant string, convert deals.Converter) *deals.Service {
	ds.WithPriceSources(
		deals.OfferingSource(off),
		deals.PlanSource(db, subs, platformTenant),
		deals.CreditBundleSource(db, subs, platformTenant),
	)
	if convert != nil {
		ds.WithConverter(convert)
	}
	return ds
}
