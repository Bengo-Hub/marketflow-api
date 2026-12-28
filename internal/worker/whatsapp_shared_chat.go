package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/whatsapppool"
)

// Chats on the shared Forever number (owner, 28 December 2026). A business without a number of its
// own is reached there by name, and most have nobody watching an inbox. So the assistant answers
// everybody who writes to it, not only leads in a follow-up, up to the same reply cap. Each answer
// is paid from the business's own WhatsApp credits; without any, notifications-api tells the
// business that somebody is waiting.

// waSharedInbound is what a message on the shared number adds to a tenant's inbound event.
type waSharedInbound struct {
	// Shared is true for the shared number; the rest is set only then.
	Shared bool `json:"shared_number"`
	// CanReply is false when the business has no WhatsApp credits.
	CanReply bool `json:"can_reply"`
	// StaffAnswering is true when somebody at the business replied by hand lately.
	StaffAnswering bool `json:"staff_answering"`
	// ConnectedAs is the name the person was just connected with, "" in a chat already going.
	ConnectedAs string `json:"connected_as"`
}

// mayAnswer reports whether the assistant answers. Somebody who only said hello was greeted when
// they were connected, so an answer waits until they say what they want.
func (s waSharedInbound) mayAnswer(text string) bool {
	return s.CanReply && !s.StaffAnswering && !(s.ConnectedAs != "" && whatsapppool.OnlyGreets(text, s.ConnectedAs))
}

// sharedChat keeps a message on the shared number with the lead or customer who wrote it, a new
// lead when the business knows neither, and lets the assistant answer.
func (h *WhatsAppAssistantHandler) sharedChat(ctx context.Context, tenantID uuid.UUID, in waInbound, shared waSharedInbound) error {
	answer := shared.mayAnswer(in.Text)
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
			return h.answerCustomer(ctx, tenantID, known.ContactID, in, answer)
		}
		if l, err = h.newWhatsAppLead(ctx, tenantID, in); err != nil || l == nil {
			return err
		}
	}
	h.logger.Info("whatsapp message on the shared number", zap.String("tenant", tenantID.String()),
		zap.String("lead", l.ID.String()), zap.Bool("answer", answer))
	return h.answerLead(ctx, in, l, answer && !teamHandlesLead(l))
}

// newWhatsAppLead saves somebody who wrote to the business as its lead. Writing first is no consent
// to WhatsApp marketing, so whatsapp_consent stays unset and follow-ups do not use WhatsApp.
func (h *WhatsAppAssistantHandler) newWhatsAppLead(ctx context.Context, tenantID uuid.UUID, in waInbound) (*ent.Lead, error) {
	phone := "+" + strings.TrimPrefix(in.From, "+")
	input := leads.CreateInput{TenantID: tenantID, Phone: &phone, Source: "whatsapp", LeadType: "customer",
		Metadata: map[string]any{"message": in.Text}}
	if name := strings.TrimSpace(in.ContactName); name != "" {
		input.FirstName = &name
	}
	res, err := leads.NewService(h.db, h.logger).Capture(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("whatsapp lead: %w", err)
	}
	return res.Lead, nil
}

// answerCustomer is answerLead for a customer who is no lead. A customer comes back with new
// questions, so the reply cap and a hand-off last leadReplyWindow, not for ever.
func (h *WhatsAppAssistantHandler) answerCustomer(ctx context.Context, tenantID, contactID uuid.UUID, in waInbound, answer bool) error {
	if _, phoneOut := contactOptOuts(ctx, h.db, tenantID, "", in.From); phoneOut {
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
	handed, _ := c.Metadata["sales_handoff_at"].(string)
	if at, err := time.Parse(time.RFC3339, handed); !answer || (err == nil && at.After(since)) {
		return nil
	}
	name := customerName(c, in)
	return h.answerChat(ctx, t, in, waChat{
		timeline: chat, conversation: "contact:" + c.ID.String(), since: since,
		sales: func(n, capN int) map[string]any {
			return map[string]any{
				"lead_name": strings.TrimSpace(deref(c.FirstName)), "channel": "whatsapp", "source": "an existing customer of the business",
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
			if err := h.markCustomerHandedOff(ctx, c, now, reason); err != nil {
				h.logger.Warn("hand-off not saved", zap.String("contact", c.ID.String()), zap.Error(err))
			}
			h.emailHandOff(ctx, t, name, "/contacts/"+c.ID.String(), in.Text, reason,
				"sales-handoff-"+c.ID.String()+"-"+now.Format(time.DateOnly))
		},
	})
}

// markCustomerHandedOff adds the hand-off to the contact in one UPDATE, leaving the rest of its
// metadata alone.
func (h *WhatsAppAssistantHandler) markCustomerHandedOff(ctx context.Context, c *ent.Contact, at time.Time, reason string) error {
	patch, err := json.Marshal(map[string]string{"sales_handoff_at": at.Format(time.RFC3339), "sales_handoff_reason": reason})
	if err != nil {
		return err
	}
	_, err = h.db.ExecContext(ctx, `UPDATE contacts
		SET metadata = (CASE WHEN jsonb_typeof(metadata) = 'object' THEN metadata ELSE '{}'::jsonb END) || $3::jsonb
		WHERE tenant_id = $1 AND id = $2`, c.TenantID, c.ID, string(patch))
	return err
}

// customerName is what the business knows the customer as, else their WhatsApp name.
func customerName(c *ent.Contact, in waInbound) string {
	for _, name := range []string{deref(c.FirstName) + " " + deref(c.LastName), in.ContactName} {
		if name = strings.Join(strings.Fields(name), " "); name != "" {
			return name
		}
	}
	return "A customer"
}
