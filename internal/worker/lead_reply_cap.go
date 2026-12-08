package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

// The assistant answers a lead on WhatsApp at most leadReplyCap times (owner, 8 December 2026:
// "keep it to max of 3 chats"). The third answer ends with the booking link and the business's
// contacts, and the lead goes to the team, so nobody's inbox is flooded.
const leadReplyCap = 3

// metaWAReplies counts the lead's own WhatsApp messages; the scoring field "replies" reads it.
const metaWAReplies = "wa_reply_count"

// convincedStatuses are the lead statuses past persuading: the cap's closing line is not added.
var convincedStatuses = map[string]bool{"qualified": true, "converted": true, "won": true, "customer": true}

// assistantReplies counts the assistant's earlier WhatsApp answers to the lead.
func assistantReplies(ctx context.Context, db *ent.Client, l *ent.Lead) int {
	n, err := db.Activity.Query().Where(
		activity.TenantID(l.TenantID), activity.EntityType("lead"), activity.EntityID(l.ID),
		activity.ActivityType("whatsapp"), activity.Direction("outbound"), activity.ExternalRefHasPrefix("wa-out-"),
	).Count(ctx)
	if err != nil {
		return 0
	}
	return n
}

// lastSentToLead is the business's latest WhatsApp message to the lead (the follow-up the lead is
// answering), so the assistant reads the reply against it.
func lastSentToLead(ctx context.Context, db *ent.Client, l *ent.Lead) string {
	a, err := db.Activity.Query().Where(
		activity.TenantID(l.TenantID), activity.EntityType("lead"), activity.EntityID(l.ID),
		activity.ActivityType("whatsapp"), activity.Direction("outbound"),
	).Order(ent.Desc(activity.FieldPerformedAt)).First(ctx)
	if err != nil || a.Body == nil {
		return ""
	}
	return strings.TrimSpace(*a.Body)
}

// closingLine ends the capped conversation: book a call, or reach the team.
func closingLine(t *ent.Tenant) string {
	var b strings.Builder
	b.WriteString("If you'd like to take this further, you can book a call here: https://marketflow.codevertexafrica.com/book/")
	b.WriteString(t.Slug)
	var contacts []string
	seen := map[string]bool{}
	addPhone := func(p string) {
		n := onlyDigits(p)
		if n == "" || seen[lastNine(n)] {
			return
		}
		seen[lastNine(n)] = true
		if !strings.HasPrefix(n, "0") {
			n = "+" + n
		}
		contacts = append(contacts, n)
	}
	if t.WhatsappNumber != nil {
		addPhone(*t.WhatsappNumber)
	}
	if p, _ := t.Metadata["contact_phone"].(string); p != "" {
		addPhone(p)
	}
	if e, _ := t.Metadata["contact_email"].(string); strings.Contains(e, "@") {
		contacts = append(contacts, strings.TrimSpace(e))
	}
	if len(contacts) > 0 {
		fmt.Fprintf(&b, ", or reach the %s team on %s", t.Name, strings.Join(contacts, " or "))
	}
	b.WriteString(". The team will also follow up with you personally.")
	return b.String()
}

// capReply is what the n-th answer (1-based) sends, and whether the lead then goes to the team.
func capReply(reply string, n int, status string, t *ent.Tenant) (string, bool) {
	if n < leadReplyCap {
		return reply, false
	}
	if convincedStatuses[strings.ToLower(status)] {
		return reply, true
	}
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return closingLine(t), true
	}
	return reply + "\n\n" + closingLine(t), true
}

// countLeadReply adds one to the lead's WhatsApp message count and rescores the lead, so a lead
// who answers the follow-up and keeps the conversation going climbs (owner, 8 December 2026).
func countLeadReply(ctx context.Context, db *ent.Client, l *ent.Lead, logger *zap.Logger) {
	fresh, err := db.Lead.Query().Where(lead.ID(l.ID)).Only(ctx)
	if err != nil {
		return
	}
	meta := map[string]any{}
	for k, v := range fresh.Metadata {
		meta[k] = v
	}
	n, _ := meta[metaWAReplies].(float64)
	meta[metaWAReplies] = n + 1
	if err := db.Lead.UpdateOneID(l.ID).SetMetadata(meta).Exec(ctx); err != nil {
		return
	}
	l.Metadata = meta
	rescoreLead(ctx, db, l.TenantID, l.ID, logger)
}

// rescoreLead recomputes the lead's score with the tenant's rules (best effort).
func rescoreLead(ctx context.Context, db *ent.Client, tenantID, leadID uuid.UUID, logger *zap.Logger) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if _, err := leads.NewService(db, logger).RecalculateScore(ctx, tenantID, leadID); err != nil {
		logger.Debug("lead rescore failed", zap.String("lead", leadID.String()), zap.Error(err))
	}
}
