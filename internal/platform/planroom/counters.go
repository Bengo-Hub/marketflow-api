// Package planroom counts what a tenant already has against its plan's structural limits
// (max_campaigns, max_funnels, max_sequences, max_contacts), for middleware.PlanGate. The limits
// themselves are subscriptions-api's; only the counting is MarketFlow's, from its own rows.
//
// These are counts of what exists, so they never reset on a timer: removing a funnel frees its
// slot. A removed campaign is set completed, a removed funnel archived and a removed sequence
// switched off, so those rows are not counted. Platform templates (scope platform) are not the
// tenant's own and are not counted either.
package planroom

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/middleware"
)

// Limit keys, as subscriptions-api's plans name them.
const (
	MaxCampaigns = "max_campaigns"
	MaxFunnels   = "max_funnels"
	MaxSequences = "max_sequences"
	MaxContacts  = "max_contacts"
)

// Counters returns one counter per limit key.
func Counters(db *ent.Client) map[string]middleware.PlanCounter {
	return map[string]middleware.PlanCounter{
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
