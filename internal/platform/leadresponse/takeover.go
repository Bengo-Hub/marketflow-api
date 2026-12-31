package leadresponse

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
)

// A person on the team taking a lead over silences every automatic message to it (owner,
// 10 December 2026: "I contacted a client and marked contacted manually but Vera still sent them
// follow up messages"). The follow-up only stopped at its next step, and Vera kept answering the
// lead's WhatsApp replies whatever the status, so she could contradict the person handling it.

// Reasons saved in the lead's sales_handoff_reason when the team takes over.
const (
	TakeoverStatus   = "the team changed the lead's status"
	TakeoverActivity = "the team contacted the lead"
	TakeoverManual   = "the team stopped automatic messages"
)

// ExitTeamTookOver is the exit reason of a follow-up a person stopped.
const ExitTeamTookOver = "team_took_over"

// HandOff marks the lead as waiting for a person, which stops the assistant from answering it, and
// returns the lead as it is now.
func HandOff(ctx context.Context, db *ent.Client, leadID uuid.UUID, reason string, at time.Time) (*ent.Lead, error) {
	set, err := metakeys.Set(map[string]any{
		"sales_handoff_at": at.UTC().Format(time.RFC3339), "sales_handoff_reason": reason})
	if err != nil {
		return nil, err
	}
	return db.Lead.UpdateOneID(leadID).Modify(set).Save(ctx)
}

// TeamTookOver stops every automatic message to the lead: its running follow-ups end now, and
// the assistant stops answering it (sales_handoff_at, the same flag a hand-off sets). A lead
// already handed off keeps its first time and reason. It reports how many follow-ups it stopped.
func TeamTookOver(ctx context.Context, db *ent.Client, tenantID, leadID uuid.UUID, reason string, at time.Time) (int, error) {
	if db == nil || leadID == uuid.Nil {
		return 0, nil
	}
	l, err := db.Lead.Query().Where(lead.ID(leadID), lead.TenantID(tenantID)).Only(ctx)
	if err != nil {
		return 0, fmt.Errorf("team took over: %w", err)
	}
	at = at.UTC()
	if _, set := l.Metadata["sales_handoff_at"].(string); !set {
		if _, err := HandOff(ctx, db, l.ID, reason, at); err != nil {
			return 0, fmt.Errorf("team took over: %w", err)
		}
	}
	n, err := db.NurtureEnrollment.Update().
		Where(nurtureenrollment.TenantID(tenantID), nurtureenrollment.LeadID(leadID), nurtureenrollment.StatusEQ("active")).
		SetStatus("cancelled").
		SetExitReason(ExitTeamTookOver).
		SetCompletedAt(at).
		ClearNextStepAt().
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("team took over: stop follow-ups: %w", err)
	}
	return n, nil
}
