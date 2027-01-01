package contacts

import (
	"context"

	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

// WhatsAppRefusedKey is the lead metadata key holding when a person emptied the WhatsApp box of a
// form. The box starts ticked (owner, 31 December 2026), so an empty one is their own "no" to
// WhatsApp. It says nothing about SMS or email, so it is no opt-out of the whole phone (OptedOutKey).
const WhatsAppRefusedKey = "whatsapp_refused_at"

// WhatsAppOffersKey is the lead metadata key with the answer to "may I also send you offers here",
// asked once in the chat (owner, 1 January 2027): {asked_at, answer: "yes" or "no", answered_at}. A
// "no" keeps offers off WhatsApp; the business still answers this person there.
const WhatsAppOffersKey = "whatsapp_offers"

// refusedWhatsApp are the numbers of a business's leads that said no to WhatsApp or to offers on it,
// by their last nine digits. The lead owns the answer; a contact with the same number is found by
// it, whether it was made from that lead or not.
func (s *Service) refusedWhatsApp(ctx context.Context, tenantID uuid.UUID) (map[string]bool, error) {
	var phones []string
	err := s.client.Lead.Query().
		Where(lead.TenantID(tenantID), lead.PhoneNotNil(), func(q *sql.Selector) {
			meta := q.C(lead.FieldMetadata)
			q.Where(sql.ExprP("(" + meta + "->>'" + WhatsAppRefusedKey + "' IS NOT NULL OR " +
				meta + "->'" + WhatsAppOffersKey + "'->>'answer' = 'no')"))
		}).
		Select(lead.FieldPhone).Scan(ctx, &phones)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(phones))
	for _, p := range phones {
		if d := nationalSubscriberDigits(p); len(d) == 9 {
			out[d] = true
		}
	}
	return out, nil
}
