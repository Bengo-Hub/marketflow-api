package worker

import (
	"context"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/adcampaigns"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

// leadAttributionEvery is how often leads with an unresolved ad click are looked at; each lead's
// own retry time (exponential backoff with jitter, leads/attribution.go) decides whether it is asked.
const leadAttributionEvery = 5 * time.Minute

// GoogleClickResolver adapts the ad campaigns service to the leads attribution sweep.
func GoogleClickResolver(svc *adcampaigns.Service) leads.ClickResolver {
	if svc == nil {
		return nil
	}
	return func(ctx context.Context, tid uuid.UUID, gclid string, at time.Time) (leads.AdClick, bool, error) {
		m, ok, err := svc.ResolveGoogleClick(ctx, tid, gclid, at)
		if !ok {
			return leads.AdClick{}, false, err
		}
		return leads.AdClick{Platform: m.Platform, AccountID: m.AccountID, ExternalID: m.ExternalID, Name: m.Name, CampaignID: m.CampaignID}, true, nil
	}
}

// RunLeadAttribution matches leads that came from a Google ad click to their campaign, so the
// campaign page counts them (owner report 2026-12-01). One worker runs each sweep.
func RunLeadAttribution(ctx context.Context, db *ent.Client, resolve leads.ClickResolver, logger *zap.Logger) {
	if resolve == nil {
		return
	}
	svc := leads.NewService(db, logger)
	log := logger.Named("lead-attribution")
	t := time.NewTicker(leadAttributionEvery)
	defer t.Stop()
	for {
		if sharedcache.ClaimPeriod(ctx, "marketflow:lead-attribution", leadAttributionEvery) {
			if n, err := svc.ResolveAdClicks(ctx, resolve, time.Now().UTC()); err != nil {
				log.Warn("lead attribution sweep failed", zap.Error(err))
			} else if n > 0 {
				log.Info("ad clicks matched to campaigns", zap.Int("leads", n))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
