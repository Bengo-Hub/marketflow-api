package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// Sprint 23 L25/L26 (away decision 25): a lead who replies on WhatsApp after the instant
// follow-up is answered by the business's customer assistant, until they ask for a person or
// name a big budget; then the owner takes over and the bot stops.

// leadReplyWindow is how long after the instant follow-up a lead's reply is answered.
const leadReplyWindow = 7 * 24 * time.Hour

// tenantHandoffKey is the tenant metadata amount at or above which a lead goes to the owner.
const tenantHandoffKey = "sales_handoff_value"

// tenantAutoReplyKey switches the assistant's answers to lead replies (unset means on).
const tenantAutoReplyKey = "sales_auto_reply"

// errLeadAmbiguous is a sender who is a follow-up lead of more than one tenant.
var errLeadAmbiguous = errors.New("the sender is a follow-up lead of more than one tenant")

// followUpLead finds the lead this sender is, among leads that got the instant follow-up in the
// last leadReplyWindow and were enrolled in a follow-up sequence (the business chose automated
// follow-up). The most recently contacted wins. Leads already handed to the owner are skipped.
//
// The phone must match in full E.164 (Kenyan 07, 01 and 254 forms read the same). These messages
// come only to the platform number (notifications-api publishes whatsapp.inbound for no tenant
// number), so the number that received them names no tenant: when the sender is a follow-up lead
// of more than one tenant, errLeadAmbiguous is returned and nobody's lead is answered.
func followUpLead(ctx context.Context, db *ent.Client, from string, now time.Time) (*ent.Lead, error) {
	want, err := tenantmod.CleanPhone(from)
	if err != nil || want == "" {
		return nil, nil
	}
	digits := lastNine(want)
	if len(digits) < 9 {
		return nil, nil
	}
	since := now.Add(-leadReplyWindow).UTC().Format(time.RFC3339)
	rows, err := db.Lead.Query().
		Where(lead.PhoneHasSuffix(digits), func(s *entsql.Selector) {
			col := s.C(lead.FieldMetadata)
			// P, not ExprP: ExprP leaves a raw "?" that Postgres rejects.
			s.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteString(col + "->>'first_reply_at' >= ").Arg(since)
			}))
			s.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteString(col + "->>'sales_handoff_at' IS NULL")
			}))
		}).
		Order(ent.Desc(lead.FieldUpdatedAt)).Limit(20).All(ctx)
	if err != nil {
		return nil, err
	}
	var found *ent.Lead
	for _, l := range rows {
		if l.Phone == nil {
			continue
		}
		if got, err := tenantmod.CleanPhone(*l.Phone); err != nil || got != want {
			continue
		}
		enrolled, err := db.NurtureEnrollment.Query().Where(nurtureenrollment.LeadID(l.ID)).Exist(ctx)
		if err != nil || !enrolled {
			continue
		}
		switch {
		case found == nil:
			found = l
		case found.TenantID != l.TenantID:
			return nil, errLeadAmbiguous
		}
	}
	return found, nil
}

type leadReplyAnswer struct {
	Reply         string `json:"reply"`
	Handoff       bool   `json:"handoff"`
	HandoffReason string `json:"handoff_reason"`
	// ReviewNotes are marketflow-ai's marketing-law notes on Reply (advice for the owner only).
	ReviewNotes []string `json:"review_notes"`
}

// handleLeadReply answers a lead's WhatsApp message. It reports whether the message was a lead's.
func (h *WhatsAppAssistantHandler) handleLeadReply(ctx context.Context, in waInbound) (bool, error) {
	l, err := followUpLead(ctx, h.db, in.From, time.Now())
	if errors.Is(err, errLeadAmbiguous) {
		// Never answered for a guessed tenant; a person replies from the timeline.
		h.logger.Warn("whatsapp lead reply refused: the sender is a lead of more than one tenant")
		return true, nil
	}
	if err != nil || l == nil {
		return false, err
	}
	return true, h.answerLead(ctx, in, l, true)
}

// answerLead records a lead's WhatsApp message on the timeline, moves a new lead to contacted, and,
// when answer is true, lets the business's assistant reply under the usual hand-off rules. The
// reply goes through notifications-api, which sends it from the channel the tenant set up (its own
// number, else the platform's).
func (h *WhatsAppAssistantHandler) answerLead(ctx context.Context, in waInbound, l *ent.Lead, answer bool) error {
	phone := ""
	if l.Phone != nil {
		phone = *l.Phone
	}
	if _, phoneOut := contactOptOuts(ctx, h.db, l.TenantID, "", phone); phoneOut {
		return nil // opted out: a lead's message, but never answered by the bot
	}
	t, err := h.db.Tenant.Get(ctx, l.TenantID)
	if err != nil {
		return err
	}
	threshold, _ := t.Metadata[tenantHandoffKey].(float64)
	ref := "wa-in-" + in.WaMessageID
	_ = logWhatsAppActivity(ctx, h.db, l, "inbound", in.Text, ref, nil)
	// The lead wrote to the business: a lead still at new is now in contact (owner 2026-11-29,
	// Owen Paul had to be moved by hand). Only new moves; a later status is never stepped back.
	markLeadContacted(ctx, h.db, l.ID)
	// Each message the lead sends counts towards their score (the "replies" scoring field).
	countLeadReply(ctx, h.db, l, h.logger)
	if !answer {
		return nil
	}
	// The assistant has answered capN times already: the team takes it from here.
	capN := salesReplyCap(ctx, h.db, l.TenantID)
	prior := assistantReplies(ctx, h.db, l)
	if prior >= capN {
		h.handOff(ctx, t, l, in.Text, fmt.Sprintf("the assistant has answered %d times", capN))
		return nil
	}
	// The business switched the assistant off (Sprint 23 L45): the message stays on the
	// timeline for a person to answer.
	if on, set := t.Metadata[tenantAutoReplyKey].(bool); set && !on {
		return nil
	}
	// A message that reads like instructions to the assistant is never answered by it: the owner
	// takes over, as for any other hand-off. Same check and bar as the social inbox.
	intent, err := askInboxIntent(ctx, h.http, h.aiURL, h.aiKey, in.Text, "whatsapp", "dm")
	if err != nil {
		return fmt.Errorf("lead reply intent: %w", err)
	}
	if intent.Injection >= InjectionBar {
		h.handOff(ctx, t, l, in.Text, "the message looked like an attempt to instruct the assistant")
		return nil
	}

	// The campaign the lead answered, and where this reply sits under the cap (Vera sales brief).
	n := prior + 1
	sales := leadSalesPayload(ctx, h.db, l, "whatsapp", n, capN, n >= capN)
	ans, err := postLeadReply(ctx, h.http, h.aiURL, h.aiKey, t, l.ID.String(), in.Text, threshold, lastSentToLead(ctx, h.db, l), sales)
	if err != nil {
		return err
	}
	// The last answer ends with the offer page, the booking link and the team's contacts, then
	// hands off, unless the lead was already handed off for another reason.
	if !ans.Handoff {
		var capped bool
		if ans.Reply, capped = capReply(ans.Reply, n, capN, l.Status, t, leadCloseInfo(ctx, h.db, l)); capped {
			ans.Handoff, ans.HandoffReason = true, fmt.Sprintf("the assistant answered %d times; the lead was sent the booking link and the team's contacts", capN)
		}
	}
	if ans.Reply != "" && h.notif != nil {
		if err := h.notif.Send(ctx, l.TenantID.String(), notifications.Message{
			Channel: "whatsapp", Recipient: "+" + strings.TrimPrefix(in.From, "+"), Body: ans.Reply,
			Metadata:       map[string]string{"source": "marketflow-worker", "kind": "sales_follow_up", "lead_id": l.ID.String()},
			IdempotencyKey: "wa-lead-reply-" + in.WaMessageID,
		}); err != nil {
			return err
		}
		_ = logWhatsAppActivity(ctx, h.db, l, "outbound", ans.Reply, "wa-out-"+in.WaMessageID, ans.ReviewNotes)
	}
	if ans.Handoff {
		h.handOff(ctx, t, l, in.Text, ans.HandoffReason)
	}
	return nil
}

// markLeadContacted moves a lead from new to contacted in one guarded UPDATE.
func markLeadContacted(ctx context.Context, db *ent.Client, leadID uuid.UUID) {
	_, _ = db.Lead.Update().Where(lead.ID(leadID), lead.StatusEQ("new")).
		SetStatus("contacted").SetContactedAt(time.Now().UTC()).Save(ctx)
}

// postLeadReply asks marketflow-ai's customer-safe assistant (Vera, lead-reply) to answer one
// message. conversation keys the conversation: a lead id, or "contact:{id}" for a social DM whose
// sender is not a lead yet (Phase 8). The WhatsApp follow-up and the social inbox both use it.
// lastSent is the business's latest message the person is answering ("" when they wrote first).
// sales is the campaign context (leadSalesPayload), nil when there is none.
func postLeadReply(ctx context.Context, hc *http.Client, aiURL, aiKey string, t *ent.Tenant, conversation, text string, threshold float64, lastSent string, sales map[string]any) (leadReplyAnswer, error) {
	payload := map[string]any{
		"tenant_id": t.ID.String(), "tenant_slug": t.Slug, "lead_id": conversation, "text": text, "handoff_value": threshold,
		"last_sent": lastSent,
		// The business's compliance rules apply to every reply (Sprint 23 L34).
		"business_type": t.BusinessType,
		// Claims the business never makes (brand context): an answer that makes one goes to the owner.
		"banned_claims": tenantBannedClaims(t),
	}
	for k, v := range sales {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, aiURL+"/api/v1/internal/os/lead-reply", bytes.NewReader(body))
	if err != nil {
		return leadReplyAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", aiKey)
	resp, err := hc.Do(req)
	if err != nil {
		return leadReplyAnswer{}, fmt.Errorf("lead-reply: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return leadReplyAnswer{}, fmt.Errorf("lead-reply: status %d", resp.StatusCode)
	}
	var a leadReplyAnswer
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		return leadReplyAnswer{}, fmt.Errorf("lead-reply: %w", err)
	}
	return a, nil
}

// handOff stops the bot for this lead and tells the business at once (Sprint 23 L26).
func (h *WhatsAppAssistantHandler) handOff(ctx context.Context, t *ent.Tenant, l *ent.Lead, lastText, reason string) {
	meta := map[string]any{}
	for k, v := range l.Metadata {
		meta[k] = v
	}
	meta["sales_handoff_at"] = time.Now().UTC().Format(time.RFC3339)
	meta["sales_handoff_reason"] = reason
	if err := h.db.Lead.UpdateOneID(l.ID).SetMetadata(meta).Exec(ctx); err != nil {
		h.logger.Warn("hand-off not saved", zap.String("lead", l.ID.String()), zap.Error(err))
	} else {
		// Asking for a person or naming a big budget scores (the "handoff_reason" rule).
		l.Metadata = meta
		rescoreLead(ctx, h.db, l.TenantID, l.ID, h.logger)
	}
	if h.notif == nil {
		return
	}
	emails, err := tenantAdminEmails(ctx, h.db, l.TenantID, tokenNoticeRoles)
	if err != nil || len(emails) == 0 {
		return
	}
	name := leadDisplayName(l)
	link := h.portalURL + "/" + t.Slug + "/leads/" + l.ID.String()
	body := fmt.Sprintf("%s needs a person to reply (%s).\n\nTheir last message on WhatsApp:\n\"%s\"\n\n"+
		"The assistant has stopped answering this lead. Reply to them on WhatsApp, and see the whole conversation here: %s",
		name, reason, strings.TrimSpace(lastText), link)
	for _, email := range emails {
		if err := h.notif.Send(ctx, l.TenantID.String(), notifications.Message{
			Channel: "email", Recipient: email, Subject: "Reply to " + name + " yourself", Body: body,
			Metadata:       map[string]string{"source": "marketflow-worker", "kind": "sales_handoff"},
			IdempotencyKey: "sales-handoff-" + l.ID.String() + "-" + email,
		}); err != nil {
			h.logger.Warn("hand-off email not sent", zap.String("lead", l.ID.String()), zap.Error(err))
		}
	}
}

// logWhatsAppActivity records one WhatsApp message on the lead's timeline. reviewNotes (the
// assistant's marketing-law notes on its own reply, advice for the owner) go in the activity's
// metadata under "review_notes", so the timeline can show them beside the message.
func logWhatsAppActivity(ctx context.Context, db *ent.Client, l *ent.Lead, direction, text, ref string, reviewNotes []string) error {
	if len(text) > 4000 {
		text = text[:4000]
	}
	create := db.Activity.Create().SetTenantID(l.TenantID).SetEntityType("lead").SetEntityID(l.ID).
		SetActivityType("whatsapp").SetDirection(direction).SetBody(text).SetSource("agent").
		SetExternalRef(ref).SetPerformedAt(time.Now().UTC())
	if len(reviewNotes) > 0 {
		if len(reviewNotes) > 10 {
			reviewNotes = reviewNotes[:10]
		}
		create = create.SetMetadata(map[string]any{"review_notes": reviewNotes})
	}
	return create.Exec(ctx)
}

// tenantBannedClaims are the shared banned claims and the business's own.
func tenantBannedClaims(t *ent.Tenant) []string {
	claims, _ := marketingos.EffectiveContext(t)["banned_claims"].([]string)
	return claims
}
