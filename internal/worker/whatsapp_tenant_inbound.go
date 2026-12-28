package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/outletview"
)

// WhatsAppTenantInboundHandler takes messages sent to a tenant's own WhatsApp number
// (notifications.whatsapp.tenant_inbound, published after notifications-api stored them in the
// tenant's inbox). When the sender is one of the tenant's leads, the message goes on the lead's
// timeline, a new lead moves to contacted, and a lead in an active follow-up is answered by the
// business's assistant under the same rules as replies on the platform number (owner 2026-11-29:
// Owen Paul wrote on WhatsApp and nothing in MarketFlow moved). A sender who is not a lead is left
// to the inbox; nothing is created for them here. An open chat is different
// (whatsapp_open_chat.go).
type WhatsAppTenantInboundHandler struct {
	a *WhatsAppAssistantHandler
}

// NewWhatsAppTenantInboundHandler shares the assistant's database, Redis, notifications client and
// marketflow-ai settings.
func NewWhatsAppTenantInboundHandler(a *WhatsAppAssistantHandler) *WhatsAppTenantInboundHandler {
	return &WhatsAppTenantInboundHandler{a: a}
}

func (*WhatsAppTenantInboundHandler) Subject() string { return "notifications.whatsapp.tenant_inbound" }
func (*WhatsAppTenantInboundHandler) Durable() string { return "marketflow-whatsapp-tenant-inbound" }

type waTenantInbound struct {
	waInbound
	TenantID string `json:"tenant_id"`
	// OutletID is set when the number written to is an outlet's own.
	OutletID string `json:"outlet_id"`
	waOpenChat
}

func (h *WhatsAppTenantInboundHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	_, in, err := eventslib.DecodeEvent[waTenantInbound](msg.Data())
	if err != nil || in.WaMessageID == "" || in.From == "" {
		return dropPoison(h.a.logger, msg, "decode whatsapp.tenant_inbound", fmt.Errorf("bad event: %v", err))
	}
	tid, err := uuid.Parse(in.TenantID)
	if err != nil {
		return dropPoison(h.a.logger, msg, "whatsapp.tenant_inbound tenant", err)
	}
	if h.a.rdb == nil || h.a.db == nil {
		return errors.New("whatsapp tenant inbound needs redis and the database")
	}
	// Once per message: Meta redelivers webhooks. The claim is given back on failure so a retry runs.
	key := "mf:wa:tmsg:" + in.WaMessageID
	if in.AnswerAll && !in.CanReply {
		// It comes again under the same id once the business has credits, and is answered then.
		key += ":unpaid"
	}
	ok, err := h.a.rdb.SetNX(ctx, key, "1", 10*time.Minute).Result()
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	work := ctx
	if in.OutletID != "" {
		// What this message adds belongs to the outlet whose number it was sent to.
		work = outletview.Creating(ctx, in.OutletID)
	}
	handle := h.process
	if in.AnswerAll {
		handle = func(ctx context.Context, tenantID uuid.UUID, msg waInbound) error {
			return h.a.openChat(ctx, tenantID, msg, in.waOpenChat)
		}
	}
	if err := handle(work, tid, in.waInbound); err != nil {
		h.a.rdb.Del(context.WithoutCancel(ctx), key)
		return err
	}
	h.a.rdb.Expire(context.WithoutCancel(ctx), key, 24*time.Hour)
	return nil
}

func (h *WhatsAppTenantInboundHandler) process(ctx context.Context, tenantID uuid.UUID, in waInbound) error {
	l, inFollowUp, err := tenantLead(ctx, h.a.db, tenantID, in.From, time.Now())
	if err != nil || l == nil {
		return err
	}
	h.a.logger.Info("whatsapp message from a lead on the tenant's number",
		zap.String("tenant", tenantID.String()), zap.String("lead", l.ID.String()), zap.Bool("answer", inFollowUp))
	return h.a.answerLead(ctx, in, l, inFollowUp)
}

// tenantLead finds the tenant's lead with this phone (full E.164 match, the most recently updated
// one) and reports whether the assistant may answer it: the lead got the instant follow-up in the
// last leadReplyWindow, is enrolled in a follow-up and was not handed to the owner.
func tenantLead(ctx context.Context, db *ent.Client, tenantID uuid.UUID, from string, now time.Time) (*ent.Lead, bool, error) {
	want, err := tenantmod.CleanPhone(from)
	if err != nil || want == "" {
		return nil, false, nil
	}
	digits := lastNine(want)
	if len(digits) < 9 {
		return nil, false, nil
	}
	rows, err := db.Lead.Query().
		Where(lead.TenantID(tenantID), lead.PhoneHasSuffix(digits)).
		Order(ent.Desc(lead.FieldUpdatedAt)).Limit(20).All(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, l := range rows {
		if l.Phone == nil {
			continue
		}
		if got, err := tenantmod.CleanPhone(*l.Phone); err != nil || got != want {
			continue
		}
		return l, leadInFollowUp(ctx, db, l, now), nil
	}
	return nil, false, nil
}

// leadInFollowUp is the assistant's answer rule for a lead (see followUpLead).
func leadInFollowUp(ctx context.Context, db *ent.Client, l *ent.Lead, now time.Time) bool {
	if _, handed := l.Metadata["sales_handoff_at"]; handed {
		return false
	}
	first, _ := l.Metadata["first_reply_at"].(string)
	at, err := time.Parse(time.RFC3339, first)
	if err != nil || now.Sub(at) > leadReplyWindow {
		return false
	}
	enrolled, err := db.NurtureEnrollment.Query().Where(nurtureenrollment.LeadID(l.ID)).Exist(ctx)
	return err == nil && enrolled
}
