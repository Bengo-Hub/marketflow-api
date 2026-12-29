package worker

import (
	"context"
	"strings"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// UnsubscribeHandler clears a contact's marketing consent when the person opts out of a message
// (unsubscribe link, STOP reply, "Stop promotions" button) handled by notifications-api, so
// MarketFlow's own campaigns honour it too. The opt-out waits on the notifications stream while the
// worker is away, and a failed one is tried again: an opt-out must never be lost.
type UnsubscribeHandler struct {
	db     *ent.Client
	logger *zap.Logger
}

// NewUnsubscribeHandler builds the handler.
func NewUnsubscribeHandler(db *ent.Client, logger *zap.Logger) *UnsubscribeHandler {
	return &UnsubscribeHandler{db: db, logger: logger.Named("unsubscribe")}
}

func (h *UnsubscribeHandler) Subject() string { return "notifications.recipient.unsubscribed" }
func (h *UnsubscribeHandler) Durable() string { return "marketflow-worker-unsubscribe" }

func (h *UnsubscribeHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	evt, err := eventslib.FromJSON(msg.Data())
	if err != nil {
		return dropPoison(h.logger, msg, "unreadable opt-out", err)
	}
	text := func(key string) string { s, _ := evt.Payload[key].(string); return s }
	tenantID, err := uuid.Parse(text("tenant_id"))
	if err != nil || strings.TrimSpace(text("address")) == "" {
		return nil // a platform opt-out, or no address to match: nothing of ours to change
	}
	n, err := ApplyUnsubscribe(ctx, h.db, tenantID, text("channel"), text("address"), evt.Timestamp)
	if err != nil {
		return err
	}
	h.logger.Info("contact opted out of marketing", zap.String("channel", text("channel")), zap.Int("contacts", n))
	return nil
}

// ApplyUnsubscribe sets the matching contacts' consent flag false: email by its normalised form,
// sms and whatsapp by the phone's last nine digits (the platform's one-number key). The opt-out is
// also recorded on their contacts and leads with its time (now for none), because an off flag may
// only mean never asked.
func ApplyUnsubscribe(ctx context.Context, db *ent.Client, tenantID uuid.UUID, channel, address string, at time.Time) (int, error) {
	if at.IsZero() {
		at = time.Now()
	}
	when := at.UTC().Format(time.RFC3339)
	switch channel {
	case "email":
		email := strings.ToLower(strings.TrimSpace(address))
		if email == "" {
			return 0, nil
		}
		if err := contacts.MarkOptedOut(ctx, db, tenantID, "email", email, when); err != nil {
			return 0, err
		}
		return db.Contact.Update().
			Where(contact.TenantID(tenantID), contact.EmailNormalized(email)).
			SetSubscribedEmail(false).Save(ctx)
	case "sms", "whatsapp":
		digits := lastNine(address)
		if len(digits) < 9 {
			return 0, nil
		}
		if err := contacts.MarkOptedOut(ctx, db, tenantID, "phone", digits, when); err != nil {
			return 0, err
		}
		return db.Contact.Update().
			Where(contact.TenantID(tenantID), contact.PhoneSubscriberDigits(digits)).
			SetSubscribedSms(false).Save(ctx)
	}
	return 0, nil
}
