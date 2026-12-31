package adsetup

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/funnels"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
)

// DefaultWebhookBase is MarketFlow's public API, where Google posts lead form leads; the platform
// service_config ads.webhook_base overrides it.
const DefaultWebhookBase = "https://marketflowapi.codevertexafrica.com"

// NewAutoOptimiser builds the optimiser the API (Undo, "check now", the internal route) and the
// worker (the schedule) share. portal is where lead pages are served (/f/{slug}).
func NewAutoOptimiser(h *Handler, aiURL, aiKey, portal string) *AutoOptimiser {
	portal = strings.TrimRight(strings.TrimSpace(portal), "/")
	// The channel was connected through the platform's YouTube client, so its tokens renew there.
	ytTokens := google.NewTokens(h.DB, h.Keys)
	return &AutoOptimiser{H: h, AIURL: aiURL, AIKey: aiKey, HTTP: &http.Client{Timeout: 40 * time.Second},
		YouTubeToken: ytTokens.AccessToken,
		Claim:        sharedcache.ClaimOnce, Logger: h.Logger.Named("auto-optimiser"), WebhookBase: DefaultWebhookBase, Portal: portal,
		Funnels: funnels.NewService(h.DB, h.Logger),
		LeadPage: func(ctx context.Context, t *ent.Tenant) string {
			// A Forever distributor's own page is their lead page (owner, 2026-11-29), as it is for
			// their posts and boosts (creative.PostKit). Anyone else has a lead page per subject.
			return actionlink.ProfileURL(portal, t)
		}}
}

// RedisLock is Handler.Lock on the shared cache library's lease.
func RedisLock(rdb redis.UniversalClient) func(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	return func(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
		l, held, err := sharedcache.TryLock(ctx, rdb, key, ttl)
		if err != nil || !held {
			return nil, false, err
		}
		return func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = l.Release(ctx) // left behind, it ends by itself after ttl
		}, true, nil
	}
}

// LeadCreator saves Google lead form leads through the leads service (one lead per Google lead).
func LeadCreator(svc *leads.Service) func(ctx context.Context, l GoogleLead) error {
	return func(ctx context.Context, l GoogleLead) error {
		meta := map[string]any{"google_lead_id": l.GoogleLeadID, "lead_form": "google"}
		if l.Gclid != "" {
			meta["gclid"] = l.Gclid
		}
		in := leads.CreateInput{TenantID: l.TenantID, Source: "google_ad", Metadata: meta}
		if l.GoogleLeadID != "" {
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("marketflow:google-lead:"+l.TenantID.String()+":"+l.GoogleLeadID))
			in.ID = &id
		}
		if l.Email != "" {
			in.Email = &l.Email
		}
		if l.Phone != "" {
			in.Phone = &l.Phone
		}
		if l.Name != "" {
			first, last, _ := strings.Cut(l.Name, " ")
			in.FirstName = &first
			if last != "" {
				in.LastName = &last
			}
		}
		_, err := svc.Create(ctx, in)
		if errors.Is(err, leads.ErrDuplicateLead) {
			return nil // Google sent it again
		}
		return err
	}
}
