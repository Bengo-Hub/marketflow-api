package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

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

// timeline is where a person's messages are kept: on their lead, or on the contact of a customer
// who is no lead.
type timeline struct {
	TenantID uuid.UUID
	Entity   string // "lead" or "contact"
	ID       uuid.UUID
}

func leadTimeline(l *ent.Lead) timeline {
	return timeline{TenantID: l.TenantID, Entity: "lead", ID: l.ID}
}

// sent are the business's messages to the person, on any channel.
func (c timeline) sent(db *ent.Client) *ent.ActivityQuery {
	return db.Activity.Query().Where(activity.TenantID(c.TenantID), activity.EntityType(c.Entity),
		activity.EntityID(c.ID), activity.Direction("outbound"))
}

// assistantReplies counts the assistant's earlier WhatsApp answers since a time (zero for all).
func assistantReplies(ctx context.Context, db *ent.Client, c timeline, since time.Time) int {
	n, err := c.sent(db).Where(activity.ActivityType("whatsapp"), activity.ExternalRefHasPrefix("wa-out-"),
		activity.PerformedAtGTE(since)).Count(ctx)
	if err != nil {
		return 0
	}
	return n
}

// lastSentTo is the business's latest WhatsApp message to the person (the follow-up they are
// answering), so the assistant reads the reply against it.
func lastSentTo(ctx context.Context, db *ent.Client, c timeline) string {
	a, err := c.sent(db).Where(activity.ActivityType("whatsapp")).Order(ent.Desc(activity.FieldPerformedAt)).First(ctx)
	if err != nil || a.Body == nil {
		return ""
	}
	return strings.TrimSpace(*a.Body)
}

// closingLine ends the capped conversation: the offer's page (when not sent yet), book a call or
// reach the team, and how to find the business. Plain text, one item per line, for WhatsApp.
func closingLine(t *ent.Tenant, ci closeInfo) string {
	sent := map[string]bool{}
	for _, u := range ci.Sent {
		sent[u] = true
	}
	var b strings.Builder
	if ci.OfferLink != "" && !sent[ci.OfferLink] {
		fmt.Fprintf(&b, "Full details: %s\n", ci.OfferLink)
	}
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
	// The business's own sales line first, then its WhatsApp number and profile contacts.
	addPhone(ci.Phone)
	if t.WhatsappNumber != nil {
		addPhone(*t.WhatsappNumber)
	}
	if p, _ := t.Metadata["contact_phone"].(string); p != "" {
		addPhone(p)
	}
	email := strings.TrimSpace(ci.Email)
	if !strings.Contains(email, "@") {
		email, _ = t.Metadata["contact_email"].(string)
		email = strings.TrimSpace(email)
	}
	if strings.Contains(email, "@") {
		contacts = append(contacts, email)
	}
	if len(contacts) > 0 {
		fmt.Fprintf(&b, ", or reach the %s team on %s", t.Name, strings.Join(contacts, " or "))
	}
	b.WriteString(".")
	if d := strings.TrimSpace(ci.Directions); d != "" {
		fmt.Fprintf(&b, "\nFind us: %s", d)
	}
	if m := strings.TrimSpace(ci.MapsURL); strings.HasPrefix(m, "https://") && !sent[m] {
		fmt.Fprintf(&b, "\nMap: %s", m)
	}
	b.WriteString("\nThe team will also follow up with you personally.")
	return b.String()
}

// capReply is what the n-th answer (1-based) sends with capN answers allowed, and whether the lead
// then goes to the team.
func capReply(reply string, n, capN int, status string, t *ent.Tenant, ci closeInfo) (string, bool) {
	if n < capN {
		return reply, false
	}
	if convincedStatuses[strings.ToLower(status)] {
		return reply, true
	}
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return closingLine(t, ci), true
	}
	return reply + "\n\n" + closingLine(t, ci), true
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
