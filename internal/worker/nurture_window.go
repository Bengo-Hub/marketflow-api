package worker

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
)

// nurtureWhatsAppWindow is a little under Meta's 24 hours, so a free-form send never lands just
// past it.
const nurtureWhatsAppWindow = 23*time.Hour + 45*time.Minute

// nurtureBodyTemplate is the notification id lead follow-ups go under (notifications-api
// templates/*/leads/follow_up), billed as utility: a follow-up answers the lead's own enquiry and
// is never a broadcast (owner, 7 December 2026).
const nurtureBodyTemplate = "leads/follow_up"

// leadWhatsAppWindowOpen reports whether the lead wrote to the business on WhatsApp recently
// enough for a free-form message. Outside the window only an approved template may go; a
// free-form step there would fail at Meta or read as a broadcast.
func leadWhatsAppWindowOpen(ctx context.Context, db *ent.Client, tenantID, leadID uuid.UUID, now time.Time) bool {
	n, err := db.Activity.Query().Where(
		activity.TenantID(tenantID),
		activity.EntityType("lead"),
		activity.EntityID(leadID),
		activity.ActivityType("whatsapp"),
		activity.Direction("inbound"),
		activity.PerformedAtGTE(now.Add(-nurtureWhatsAppWindow)),
	).Count(ctx)
	return err == nil && n > 0
}
