// Package planroom counts what a tenant already has against its plan's limits (max_campaigns,
// max_funnels, max_sequences, max_contacts, and max_leads per period), for middleware.PlanGate. The limits
// themselves are subscriptions-api's; only the counting is MarketFlow's, from its own rows.
//
// The structural ones are counts of what exists, so they never reset on a timer: removing a funnel frees its
// slot. A removed campaign is set completed, a removed funnel archived and a removed sequence
// switched off, so those rows are not counted. Platform templates (scope platform) are not the
// tenant's own and are not counted either.
package planroom

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/middleware"
)

// Limit keys, as subscriptions-api's plans name them.
const (
	MaxCampaigns = "max_campaigns"
	MaxFunnels   = "max_funnels"
	MaxSequences = "max_sequences"
	MaxContacts  = "max_contacts"
	MaxLeads     = "max_leads"
)

// PeriodStart reads the start of a tenant's current billing period (subscriptions PeriodStart).
type PeriodStart func(ctx context.Context, tenantID string) (time.Time, bool)

// Counters returns one counter per limit key. max_leads is the one period limit: it counts the
// leads made since the current billing period started, so it starts again at each renewal
// (owner, 2026-12-01). Without a known period it counts nothing, so it never blocks.
func Counters(db *ent.Client, periodStart PeriodStart) map[string]middleware.PlanCounter {
	return map[string]middleware.PlanCounter{
		MaxLeads: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			if periodStart == nil {
				return 0, nil
			}
			from, ok := periodStart(ctx, tenantID.String())
			if !ok {
				return 0, nil
			}
			return db.Lead.Query().Where(lead.TenantID(tenantID), lead.CreatedAtGTE(from)).Count(ctx)
		},
		MaxCampaigns: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			return db.Campaign.Query().
				Where(campaign.TenantID(tenantID), campaign.ScopeEQ("tenant"), campaign.StatusNotIn("completed", "failed")).
				Count(ctx)
		},
		MaxFunnels: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			return db.Funnel.Query().
				Where(funnel.TenantID(tenantID), funnel.StatusNotIn("archived")).
				Count(ctx)
		},
		MaxSequences: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			return db.NurtureSequence.Query().
				Where(nurturesequence.TenantID(tenantID), nurturesequence.ScopeEQ("tenant"), nurturesequence.Active(true)).
				Count(ctx)
		},
		MaxContacts: func(ctx context.Context, tenantID uuid.UUID) (int, error) {
			return db.Contact.Query().Where(contact.TenantID(tenantID)).Count(ctx)
		},
	}
}
