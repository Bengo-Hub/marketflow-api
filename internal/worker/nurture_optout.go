package worker

import (
	"context"
	"fmt"
	"strings"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// nurtureChannelAfterOptOut decides where a nurture step may go once the person's opt-outs are
// known (Sprint 23 flag, decided 2026-11-10 while the owner was away): a step on an opted-out
// channel goes by email when the person has an email they did not opt out of; otherwise it is
// not sent. SMS and WhatsApp share one phone opt-out, as STOP sets it.
func nurtureChannelAfterOptOut(channel, recipient, email string, emailOut, phoneOut bool) (string, string, bool) {
	switch channel {
	case "sms", "whatsapp":
		if !phoneOut {
			return channel, recipient, true
		}
		if email != "" && !emailOut {
			return "email", email, true
		}
		return "", "", false
	default:
		if emailOut {
			return "", "", false
		}
		return channel, recipient, true
	}
}

// contactOptOuts reports whether any of the tenant's contacts with this email or phone opted out
// of email or of SMS/WhatsApp, matched the way ApplyUnsubscribe sets them (normalised email; a
// phone's last nine digits). On an error nobody may be written to: a failed read counted as "not
// opted out" until 2026-12-31, so a busy database could have sent a message to someone who said STOP.
func contactOptOuts(ctx context.Context, db *ent.Client, tenantID uuid.UUID, email, phone string) (emailOut, phoneOut bool, err error) {
	if e := strings.ToLower(strings.TrimSpace(email)); e != "" {
		emailOut, err = db.Contact.Query().
			Where(contact.TenantID(tenantID), contact.EmailNormalized(e), optedOut("email")).
			Exist(ctx)
		if err != nil {
			return true, true, fmt.Errorf("read the opt-outs: %w", err)
		}
	}
	if d := lastNine(phone); len(d) == 9 {
		phoneOut, err = db.Contact.Query().
			Where(contact.TenantID(tenantID), contact.PhoneSubscriberDigits(d), optedOut("phone")).
			Exist(ctx)
		if err != nil {
			return true, true, fmt.Errorf("read the opt-outs: %w", err)
		}
	}
	return emailOut, phoneOut, nil
}

// optedOut matches a contact with a recorded opt-out on the channel (metadata.opted_out.{channel},
// set by contacts.MarkOptedOut on an unsubscribe link or a STOP reply). subscribed_email and
// subscribed_sms are marketing consent, false by default for every new contact (Kenya Data
// Protection Act), so they never mean the person opted out: reading them that way cancelled every
// Meta lead's follow-up as "unsubscribed" (2026-12-08).
func optedOut(channel string) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		// channel is one of the two fixed words below, never input, so it is written in directly.
		s.Where(entsql.ExprP("jsonb_exists(COALESCE(" + s.C(contact.FieldMetadata) + "->'" + contacts.OptedOutKey + "', '{}'::jsonb), '" + channel + "')"))
	}
}

func lastNine(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) > 9 {
		d = d[len(d)-9:]
	}
	return d
}
