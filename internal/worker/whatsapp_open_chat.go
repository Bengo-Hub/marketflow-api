package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/personname"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/whatsapppool"
)

// Open chats (owner, 28 December 2026): Forever business owners share one WhatsApp number, or link
// their own, and most have nobody watching an inbox. So the assistant answers everybody who writes
// to them, not only leads in a follow-up, up to the same reply cap. notifications-api says which
// chats are open. Each answer is paid from the business's own WhatsApp credits; without any,
// notifications-api tells the business that somebody is waiting.

// waOpenChat is what a message in an open chat adds to a tenant's inbound event.
type waOpenChat struct {
	// AnswerAll is true for an open chat; the rest is set only then.
	AnswerAll bool `json:"answer_all"`
	// CanReply is false when the business has no WhatsApp credits.
	CanReply bool `json:"can_reply"`
	// StaffAnswering is true when somebody at the business replied by hand lately.
	StaffAnswering bool `json:"staff_answering"`
	// ConnectedAs is the name the person was just connected with, "" in a chat already going.
	ConnectedAs string `json:"connected_as"`
	// OwnNumber is true on the business's own number rather than the shared one. Friends and family
	// write there too, so only somebody who shows interest becomes a lead (owner, 28 December 2026).
	OwnNumber bool `json:"own_number"`
}

// mayAnswer reports whether the assistant answers. Somebody who only said hello was greeted when
// they were connected, so an answer waits until they say what they want.
func (s waOpenChat) mayAnswer(text string) bool {
	return s.CanReply && !s.StaffAnswering && !(s.ConnectedAs != "" && whatsapppool.OnlyGreets(text, s.ConnectedAs))
}

// openChat keeps a message with the lead or customer who wrote it, else with a new lead (on an own
// number: a contact until they show interest), and lets the assistant answer.
func (h *WhatsAppAssistantHandler) openChat(ctx context.Context, tenantID uuid.UUID, in waInbound, chat waOpenChat) error {
	answer := chat.mayAnswer(in.Text)
	l, _, err := tenantLead(ctx, h.db, tenantID, in.From, time.Now())
	if err != nil {
		return err
	}
	if l == nil {
		// A customer is never made a lead (owner, 2 December 2026): the chat stays on their contact.
		known, err := contacts.MatchKnown(ctx, h.db, tenantID, "", in.From)
		if err != nil {
			return err
		}
		if known.IsCustomer {
			return h.answerContact(ctx, tenantID, known.ContactID, in, answer)
		}
		if chat.OwnNumber {
			interested, judgeErr := h.judgeInterest(ctx, tenantID, &in)
			if judgeErr != nil || !interested {
				id, err := h.whatsAppContact(ctx, tenantID, known.ContactID, in)
				if err != nil {
					return err
				}
				// A message nobody could judge is kept here and tried again.
				if err := h.answerContact(ctx, tenantID, id, in, answer && judgeErr == nil); err != nil {
					return err
				}
				return judgeErr
			}
		}
		if l, err = h.newWhatsAppLead(ctx, tenantID, known.ContactID, in); err != nil || l == nil {
			return err
		}
	}
	h.logger.Info("whatsapp message in an open chat", zap.String("tenant", tenantID.String()),
		zap.String("lead", l.ID.String()), zap.Bool("answer", answer))
	return h.answerLead(ctx, in, l, answer && !teamHandlesLead(l))
}

// interested reports whether a message asks about something the business offers: a product, a price
// or the business itself. bar is how sure the judgment must be.
func (a intentAnswer) interested(bar float64) bool {
	return a.Injection < InjectionBar &&
		(a.Interest >= bar || (a.Confidence >= bar && strings.HasPrefix(a.Intent, "buyer_")))
}

// judgeInterest judges a message by the business's own intent bar and keeps the judgment on in, so
// the answer does not ask again.
func (h *WhatsAppAssistantHandler) judgeInterest(ctx context.Context, tenantID uuid.UUID, in *waInbound) (bool, error) {
	t, err := h.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return false, err
	}
	a, err := postInboxIntent(ctx, h.http, h.aiURL, h.aiKey, map[string]any{
		"text": in.Text, "platform": "whatsapp", "kind": "dm", "interest": true})
	if err != nil {
		return false, fmt.Errorf("whatsapp interest: %w", err)
	}
	in.intent = &a
	return a.interested(marketingos.InboxPolicyOf(t.Metadata).IntentBar), nil
}

// whatsAppContact is where the chat of somebody who is no lead is kept: the contact the business
// already has (known), else a new one with every consent off.
func (h *WhatsAppAssistantHandler) whatsAppContact(ctx context.Context, tenantID, known uuid.UUID, in waInbound) (uuid.UUID, error) {
	if known != uuid.Nil {
		return known, nil
	}
	phone := "+" + strings.TrimPrefix(in.From, "+")
	input := contacts.CreateInput{TenantID: tenantID, Phone: &phone, ContactType: "prospect",
		Metadata: map[string]any{"source": "whatsapp"}}
	if name := strings.TrimSpace(in.ContactName); name != "" {
		input.FirstName = &name
	}
	c, err := contacts.NewService(h.db, h.logger).Create(ctx, input)
	if err != nil {
		return uuid.Nil, fmt.Errorf("whatsapp contact: %w", err)
	}
	return c.ID, nil
}

// newWhatsAppLead saves somebody who wrote to the business as its lead. Writing first is no consent
// to WhatsApp marketing, so whatsapp_consent stays unset and follow-ups do not use WhatsApp. A chat
// already going on their contact (uuid.Nil for none) comes along, with its hand-off to a person.
func (h *WhatsAppAssistantHandler) newWhatsAppLead(ctx context.Context, tenantID, contactID uuid.UUID, in waInbound) (*ent.Lead, error) {
	phone := "+" + strings.TrimPrefix(in.From, "+")
	since := time.Now().UTC().Add(-leadReplyWindow)
	meta := map[string]any{"message": in.Text}
	if contactID != uuid.Nil {
		c, err := h.db.Contact.Query().Where(contact.ID(contactID), contact.TenantID(tenantID)).Only(ctx)
		if err != nil {
			return nil, err
		}
		meta["contact_id"] = contactID.String()
		if contactHandedOff(c, since) {
			meta["sales_handoff_at"], meta["sales_handoff_reason"] = c.Metadata["sales_handoff_at"], c.Metadata["sales_handoff_reason"]
		}
	}
	input := leads.CreateInput{TenantID: tenantID, Phone: &phone, Source: "whatsapp", LeadType: "customer", Metadata: meta}
	if name := strings.TrimSpace(in.ContactName); name != "" {
		input.FirstName = &name
	}
	res, err := leads.NewService(h.db, h.logger).Capture(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("whatsapp lead: %w", err)
	}
	if res.Lead != nil && contactID != uuid.Nil {
		// The recent chat moves to the lead, so its page shows all of it and the answers already
		// given count under the reply cap.
		if err := h.db.Activity.Update().Where(activity.TenantID(tenantID), activity.EntityType("contact"), activity.EntityID(contactID),
			activity.ActivityType("whatsapp"), activity.PerformedAtGTE(since)).
			SetEntityType("lead").SetEntityID(res.Lead.ID).Exec(ctx); err != nil {
			h.logger.Warn("whatsapp chat not moved to the lead", zap.String("lead", res.Lead.ID.String()), zap.Error(err))
		}
	}
	return res.Lead, nil
}

// contactHandedOff reports whether the assistant left the contact's chat to a person after since.
func contactHandedOff(c *ent.Contact, since time.Time) bool {
	handed, _ := c.Metadata["sales_handoff_at"].(string)
	at, err := time.Parse(time.RFC3339, handed)
	return err == nil && at.After(since)
}

// answerContact is answerLead for somebody who is no lead: a customer, or a person who has shown no
// interest yet. They come back with new questions, so the reply cap and a hand-off last
// leadReplyWindow, not for ever.
func (h *WhatsAppAssistantHandler) answerContact(ctx context.Context, tenantID, contactID uuid.UUID, in waInbound, answer bool) error {
	if _, phoneOut, err := contactOptOuts(ctx, h.db, tenantID, "", in.From); err != nil {
		return err
	} else if phoneOut {
		return nil
	}
	t, err := h.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return err
	}
	c, err := h.db.Contact.Query().Where(contact.ID(contactID), contact.TenantID(tenantID)).Only(ctx)
	if err != nil {
		return err
	}
	chat := timeline{TenantID: tenantID, Entity: "contact", ID: c.ID}
	logWhatsAppInbound(ctx, h.db, chat, in)

	since := time.Now().UTC().Add(-leadReplyWindow)
	if !answer || contactHandedOff(c, since) {
		return nil
	}
	name, source := contactName(c, in), "WhatsApp"
	if contacts.IsCustomerContact(c) {
		source = "an existing customer of the business"
	}
	return h.answerChat(ctx, t, in, waChat{
		timeline: chat, conversation: "contact:" + c.ID.String(), since: since,
		sales: func(n, capN int) map[string]any {
			return map[string]any{
				"lead_name": personname.Of(deref(c.FirstName), deref(c.FirstName)+" "+deref(c.LastName)), "channel": "whatsapp", "source": source,
				"reply_number": n, "reply_cap": capN, "closing": n >= capN, "sent_links": sentLinks(ctx, h.db, chat),
			}
		},
		closing: func() closeInfo {
			ci := tenantCloseInfo(ctx, h.db, tenantID)
			ci.Sent = sentLinks(ctx, h.db, chat)
			return ci
		},
		handOff: func(reason string) {
			now := time.Now().UTC()
			if err := h.markContactHandedOff(ctx, c, now, reason); err != nil {
				h.logger.Warn("hand-off not saved", zap.String("contact", c.ID.String()), zap.Error(err))
			}
			h.emailHandOff(ctx, t, name, "/contacts/"+c.ID.String(), in.Text, reason,
				"sales-handoff-"+c.ID.String()+"-"+now.Format(time.DateOnly))
		},
	})
}

// markContactHandedOff adds the hand-off to the contact in one UPDATE, leaving the rest of its
// metadata alone.
func (h *WhatsAppAssistantHandler) markContactHandedOff(ctx context.Context, c *ent.Contact, at time.Time, reason string) error {
	patch, err := json.Marshal(map[string]string{"sales_handoff_at": at.Format(time.RFC3339), "sales_handoff_reason": reason})
	if err != nil {
		return err
	}
	_, err = h.db.ExecContext(ctx, `UPDATE contacts
		SET metadata = (CASE WHEN jsonb_typeof(metadata) = 'object' THEN metadata ELSE '{}'::jsonb END) || $3::jsonb
		WHERE tenant_id = $1 AND id = $2`, c.TenantID, c.ID, string(patch))
	return err
}

// contactName is what the business knows the person as, else their WhatsApp name.
func contactName(c *ent.Contact, in waInbound) string {
	for _, name := range []string{deref(c.FirstName) + " " + deref(c.LastName), in.ContactName} {
		if name = strings.Join(strings.Fields(name), " "); name != "" {
			return name
		}
	}
	return "A customer"
}
