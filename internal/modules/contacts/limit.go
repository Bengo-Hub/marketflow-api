package contacts

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// MetaOverLimit is set on a contact kept past the plan's max_contacts (planroom.MetaOverLimit).
const MetaOverLimit = "over_plan_limit"

// ContactLimit reads the tenant's max_contacts standing (owner, 2026-12-02). A contact typed in by
// hand is refused at the limit by the plan gate on POST /contacts; a bulk import stops at it; a
// contact from POS, ordering, a lead or a sync is never lost: it is kept, flagged, and the owner
// is told once a period. planroom.ContactLimit is the production one.
type ContactLimit interface {
	// Standing is the limit (-1: none) and how many contacts the tenant has.
	Standing(ctx context.Context, tenantID uuid.UUID) (limit, used int)
	// Kept tells the tenant's admins, once a period, that contacts were kept past the limit.
	Kept(tenantID uuid.UUID, limit int)
}

// WithContactLimit holds contacts to the plan's max_contacts; nil keeps every contact.
func (s *Service) WithContactLimit(l ContactLimit) *Service {
	s.contactLimit = l
	return s
}

// overLimit reports, before a new contact is written, whether it is past the limit (-1: not).
func (s *Service) overLimit(ctx context.Context, tenantID uuid.UUID) int {
	if s.contactLimit == nil {
		return -1
	}
	limit, used := s.contactLimit.Standing(ctx, tenantID)
	if limit >= 0 && used >= limit {
		return limit
	}
	return -1
}

// importGate decides, per new contact of a bulk import, whether it is written, written and
// flagged, or skipped. stop is the user's own import (it stops at the limit); otherwise it is a
// sync or a migration (it keeps every row, flagged past the limit).
type importGate struct {
	limit, used int
	stop        bool
	skipped     int
	flagged     int
}

const (
	gateWrite = iota
	gateFlag
	gateSkip
)

func (g *importGate) next() int {
	if g.limit < 0 {
		return gateWrite
	}
	if g.used >= g.limit {
		if g.stop {
			g.skipped++
			return gateSkip
		}
		g.flagged++
		g.used++
		return gateFlag
	}
	g.used++
	return gateWrite
}

// LimitMessage says how many rows went in and that the plan's limit stopped the rest.
func LimitMessage(created, limit, skipped int) string {
	return fmt.Sprintf("Imported %d new contacts. Your plan allows %d contacts and that limit was reached, so %d rows were not imported. Upgrade your plan to import the rest.",
		created, limit, skipped)
}
