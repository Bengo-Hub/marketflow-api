package presence

import (
	"context"
	"fmt"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
)

// Wiring is what the API and the worker already hold; Wire turns it into the service, so both
// build it the same way.
type Wiring struct {
	DB         *ent.Client
	Keys       *encryption.KeyProvider
	MetaSecret meta.SecretSource
	Cache      *sharedcache.Aside // the shared tenant cache (auth-api's record)
	AuthURL    string
	Syncer     *tenant.Syncer       // storefront and head office address
	Brand      *marketingos.Service // brand voice
	Gate       *adtier.Gate
	Portal     string
	AIURL      string
	Key        string // the internal service key (marketflow-ai and ordering)
	// OrderingURL reaches ordering's Business Profile routes; empty leaves the Business Profile out.
	OrderingURL string
}

// tenantCacheTTL is how long the tenant cache keeps auth-api's record for this work.
const tenantCacheTTL = 10 * time.Minute

// Wire builds the service.
func Wire(w Wiring) *Service {
	d := Deps{DB: w.DB, Keys: w.Keys, MetaSecret: w.MetaSecret, Portal: w.Portal, AIURL: w.AIURL, AIKey: w.Key,
		OrderingURL: w.OrderingURL, OrderingKey: w.Key}
	if w.Cache != nil && w.AuthURL != "" {
		d.Details = func(ctx context.Context, slug string) (sharedcache.TenantDetails, error) {
			return sharedcache.GetTenantDetails(ctx, w.Cache, w.AuthURL, slug, tenantCacheTTL)
		}
	}
	if w.Syncer != nil {
		d.Account = func(ctx context.Context, slug string) (string, string, string, error) {
			p, err := w.Syncer.AuthProfile(ctx, slug)
			if err != nil || p == nil {
				return "", "", "", fmt.Errorf("account record: %w", err)
			}
			return p.Storefront, p.Address, p.City, nil
		}
	}
	if w.Brand != nil {
		d.Voice = func(ctx context.Context, tid uuid.UUID) string {
			bc, err := w.Brand.GetBrandContext(ctx, tid)
			if err != nil {
				return ""
			}
			return bc.Voice
		}
		d.Offers = func(ctx context.Context, tid uuid.UUID) []string {
			bc, err := w.Brand.GetBrandContext(ctx, tid)
			if err != nil {
				return nil
			}
			return bc.Offers
		}
	}
	if w.Gate != nil {
		d.Gate = w.Gate.Has
	}
	return New(d)
}
