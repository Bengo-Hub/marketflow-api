package presence

import (
	"context"
	"net/http"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
)

// Deps are what the API and the worker give the service.
type Deps struct {
	DB         *ent.Client
	Keys       *encryption.KeyProvider
	MetaSecret meta.SecretSource
	// Details reads the shared tenant cache (auth-api's record).
	Details func(ctx context.Context, slug string) (sharedcache.TenantDetails, error)
	// Account adds what the cache does not carry: the storefront and the head office address.
	Account func(ctx context.Context, slug string) (storefront, address, city string, err error)
	Voice   func(ctx context.Context, tid uuid.UUID) string
	Offers  func(ctx context.Context, tid uuid.UUID) []string
	Gate   func(ctx context.Context, tid uuid.UUID, feature string) bool

	Portal, AIURL, AIKey, OrderingURL, OrderingKey string
}

// New builds the service on the existing clients: the Meta client, the YouTube channel calls with
// the YouTube connection's tokens, and ordering's Business Profile routes.
func New(d Deps) *Service {
	s := &Service{DB: d.DB, Voice: d.Voice, Offers: d.Offers, Portal: d.Portal, Gate: d.Gate,
		Writer:  &fieldsuggest.Client{URL: d.AIURL, Key: d.AIKey},
		Remotes: map[string]Remote{}}
	if d.Details != nil {
		s.Identity = func(ctx context.Context, t *ent.Tenant) (Identity, error) {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			det, err := d.Details(cctx, t.Slug)
			if err != nil {
				return Identity{}, err
			}
			id := IdentityFrom(det)
			if d.Account != nil {
				if id.Storefront, id.Address, id.City, err = d.Account(cctx, t.Slug); err != nil {
					return Identity{}, err
				}
			}
			return id, nil
		}
	}
	if d.Keys != nil {
		graph := meta.NewClient("")
		if d.MetaSecret != nil {
			graph = graph.WithSecret(d.MetaSecret)
		}
		s.Remotes[Facebook] = &FacebookRemote{Graph: graph, Decrypt: d.Keys.Decrypt}
		tokens := google.NewTokens(d.DB, d.Keys)
		s.Remotes[YouTube] = &YouTubeRemote{HTTP: &http.Client{Timeout: 20 * time.Second}, Token: tokens.AccessToken}
	}
	if strings.TrimSpace(d.OrderingURL) != "" && d.OrderingKey != "" {
		c := gbp.Client{Base: d.OrderingURL, Key: d.OrderingKey}
		s.GBP, s.Google = &GBPRemote{Client: SharedGBP{C: c}}, c
	}
	return s
}

// IdentityFrom maps the tenant cache's record. Contacts follow the support routing rule
// (sharedcache.ResolveSupportContact), the one every service uses to tell a customer how to
// reach a business.
func IdentityFrom(d sharedcache.TenantDetails) Identity {
	sc := sharedcache.ResolveSupportContact(d)
	id := Identity{Name: d.Name, LogoURL: d.LogoURL, Website: d.Website, Email: sc.Email, Phone: sc.Phone,
		WhatsApp: sc.WhatsApp, Country: d.Country, Timezone: d.Timezone, Hours: d.TenantOpeningHours()}
	id.ReviewURL, _ = d.Metadata["google_review_url"].(string)
	for _, u := range append([]string{d.UseCase}, d.UseCases...) {
		if u = strings.TrimSpace(u); u != "" && !contains(id.UseCases, u) {
			id.UseCases = append(id.UseCases, u)
		}
	}
	return id
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
