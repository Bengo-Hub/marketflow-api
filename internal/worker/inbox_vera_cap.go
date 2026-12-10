package worker

import (
	"context"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// DMs follow the same reply cap as a lead's WhatsApp chat (owner, 9 December 2026): Vera answers a
// Facebook or Instagram conversation at most sales.reply_cap times (default 3). Her last answer
// ends with the closing block (offer page, booking link, the team's contacts, map), and after it
// the conversation waits for a person.

// veraDMAnswers counts Vera's replies in this DM thread: the contact's other DMs that she answered
// or handed off with a reply. The item being answered now is not counted.
func veraDMAnswers(ctx context.Context, db *ent.Client, a *ent.Activity) int {
	n, err := db.Activity.Query().Where(
		activity.TenantID(a.TenantID), activity.ActivityType("dm"),
		activity.EntityType(a.EntityType), activity.EntityID(a.EntityID), activity.IDNEQ(a.ID),
		func(s *entsql.Selector) {
			s.Where(sqljson.ValueIn(activity.FieldMetadata, []any{"answered", "handed off"}, sqljson.Path("vera")))
		},
	).Count(ctx)
	if err != nil {
		return 0
	}
	return n
}

// teamHandlesLead reports whether a person has taken the lead over (a status change, a logged
// contact, Stop automatic messages, or an earlier hand-off): Vera stays quiet in its DMs too.
func teamHandlesLead(l *ent.Lead) bool {
	at, _ := l.Metadata["sales_handoff_at"].(string)
	return at != ""
}

// tenantCloseInfo is the closing block's contacts for a conversation with no lead: the sales.*
// settings, else the business's own facts (auth-api and the website).
func tenantCloseInfo(ctx context.Context, db *ent.Client, tenantID uuid.UUID) closeInfo {
	ci := closeInfo{
		Phone:      svcconfig.TenantValue(ctx, db, tenantID, keySalesPhone),
		Email:      svcconfig.TenantValue(ctx, db, tenantID, keySalesEmail),
		MapsURL:    svcconfig.TenantValue(ctx, db, tenantID, keySalesMapsURL),
		Directions: svcconfig.TenantValue(ctx, db, tenantID, keySalesDirections),
	}
	if businessFactsFor != nil && (ci.Phone == "" || ci.Email == "" || ci.Directions == "") {
		if f, err := businessFactsFor(ctx, tenantID); err == nil {
			fillCloseFromFacts(&ci, f)
		}
	}
	return ci
}
