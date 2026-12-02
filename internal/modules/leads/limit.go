package leads

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// MetaOverLimit is set on a lead kept past the plan's max_leads (planroom.MetaOverLimit).
const MetaOverLimit = "over_plan_limit"

// LeadLimit holds a new person to the tenant's max_leads for the billing period (owner,
// 2026-12-02). The plan numbers are subscriptions-api's and the mode is service_config
// plan.max_leads.mode; planroom.LeadLimit is the production one.
type LeadLimit interface {
	// NewLead says, for a new person, whether to refuse the lead (block) or keep it flagged
	// (over), and the limit. manual is a lead entered by hand.
	NewLead(ctx context.Context, tenantID uuid.UUID, manual bool) (block, over bool, limit int)
	// Kept tells the tenant's admins, once a period, that a lead was kept past the limit.
	Kept(tenantID uuid.UUID, limit int)
}

// LimitError is a new lead refused at the plan's max_leads (402 usage_limit_exceeded).
type LimitError struct{ Limit int }

func (e *LimitError) Error() string {
	return fmt.Sprintf("Your plan allows %d new leads this billing period. Upgrade for more, or wait for the next period.", e.Limit)
}

// Body is the API answer the UI's limit-reached prompt reads.
func (e *LimitError) Body() map[string]any {
	return map[string]any{
		"code": "usage_limit_exceeded", "error": e.Error(), "metric": "max_leads", "limit": e.Limit,
		"upgrade": true, "upgrade_path": "/settings/billing",
	}
}

// WithLeadLimit holds new leads to the plan's max_leads; nil keeps every lead.
func (s *Service) WithLeadLimit(l LeadLimit) *Service {
	s.leadLimit = l
	return s
}

// checkLimit is run for a new person: it refuses the lead, or marks it kept past the limit.
func (s *Service) checkLimit(ctx context.Context, in *CreateInput) (keptOver int, err error) {
	if s.leadLimit == nil {
		return -1, nil
	}
	block, over, limit := s.leadLimit.NewLead(ctx, in.TenantID, in.Manual)
	if block {
		return -1, &LimitError{Limit: limit}
	}
	if !over {
		return -1, nil
	}
	in.Metadata = mergeMetadata(in.Metadata, map[string]any{MetaOverLimit: "max_leads"})
	return limit, nil
}
