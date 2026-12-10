package worker

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/inbox"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Phase 8 steps 2 and 3 (owner, 2026-12-08): Vera answers Messenger and Instagram DMs on her own,
// and a conversation that shows intent becomes a lead on its own.
//
//   - Who answers: the same customer-safe lead-reply assistant as the WhatsApp follow-up, one
//     conversation per person (the lead once there is one, else the contact), with the same
//     hand-offs: asks for a person, a budget at or above the hand-off value, a banned claim, an
//     answer it cannot give, no credits. A hand-off reply leaves the item open for a person.
//   - When: a tagged DM on Facebook or Instagram, not flagged as an injection and not a complaint,
//     while the business has its assistant on (sales_auto_reply, default on). Meta's 24 hour
//     window is the reply path's own check.
//   - Lead: a buyer tag, an email or phone in the message, or a request to book or visit. The
//     lead's sequence then starts as for any lead.

var (
	emailInText = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	phoneInText = regexp.MustCompile(`\+?\d[\d \-]{7,14}\d`)
	bookingAsk  = regexp.MustCompile(`(?i)\b(book|booking|appointment|schedule|reserve|visit|demo|meet|register|enrol|enroll|sign ?up)\b`)
)

// contactDetails are the email and phone a person wrote in a message, if any.
func contactDetails(text string) (email, phone string) {
	email = emailInText.FindString(text)
	if m := phoneInText.FindString(text); m != "" {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' || r == '+' {
				return r
			}
			return -1
		}, m)
		if n := len(strings.TrimPrefix(digits, "+")); n >= 9 && n <= 15 {
			phone = digits
		}
	}
	return email, phone
}

// showsIntent reports whether a DM should become a lead.
func showsIntent(intent, text string) bool {
	if strings.HasPrefix(intent, "buyer_") {
		return true
	}
	if e, p := contactDetails(text); e != "" || p != "" {
		return true
	}
	return bookingAsk.MatchString(text)
}

// WithVera lets Vera answer DMs and log leads (Phase 8). Without it the tagger keeps the fixed
// automatic answer for DMs.
// hasFeature is the plan check (subscriptions ConsumerHasFeature: the platform owner passes, an
// outage passes); nil skips it.
func (t *InboxTagger) WithVera(keys *encryption.KeyProvider, g *inbox.Graph, ls *leads.Service, hasFeature func(ctx context.Context, tenantID, code string) bool) *InboxTagger {
	t.vera = func(ctx context.Context, a *ent.Activity, intent string) bool {
		return t.veraAnswer(ctx, keys, g, ls, hasFeature, a, intent)
	}
	return t
}

// VeraPlanFeature is the plan feature Vera needs to answer DMs: the AI chat agent (Lite and up),
// the same assistant as the website widget. Her turns count against chat_turns_daily and the AI
// credits like any other chat.
const VeraPlanFeature = "ai_chat_agent"

// veraAnswer handles one tagged DM. It reports whether Vera took it (so the fixed automatic answer
// does not also go out).
func (t *InboxTagger) veraAnswer(ctx context.Context, keys *encryption.KeyProvider, g *inbox.Graph, ls *leads.Service, hasFeature func(ctx context.Context, tenantID, code string) bool, a *ent.Activity, intent string) bool {
	platform, _ := a.Metadata["platform"].(string)
	if a.ActivityType != "dm" || (platform != "facebook" && platform != "instagram") || intent == "complaint" {
		return false
	}
	tn, err := t.db.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return false
	}
	if on, set := tn.Metadata[tenantAutoReplyKey].(bool); set && !on {
		return false // the business switched its assistant off: the DM waits for a person
	}
	// The platform default, inherited unless the business chose (marketingos.VeraDMOn); off keeps the
	// fixed automatic answer for DMs.
	if !marketingos.VeraDMOn(tn.Metadata, svcconfig.Value(ctx, t.db, uuid.Nil, marketingos.PlatformVeraDMKey)) {
		return false
	}
	// The plan: other tenants need the AI chat agent on their plan; the platform owner always has it.
	if hasFeature != nil && !hasFeature(ctx, a.TenantID.String(), VeraPlanFeature) {
		return false
	}
	text := ""
	if a.Body != nil {
		text = *a.Body
	}
	conversation := "contact:" + a.EntityID.String()
	if id, _ := a.Metadata["lead_id"].(string); id != "" {
		conversation = id
	} else if showsIntent(intent, text) && ls != nil {
		email, phone := contactDetails(text)
		if l, err := inbox.PromoteItem(ctx, t.db, ls, a.TenantID, a, email, phone, false); err != nil {
			t.logger.Warn("dm lead not logged", zap.String("activity", a.ID.String()), zap.Error(err))
		} else if l != nil {
			conversation = l.ID.String()
		}
	}
	threshold, _ := tn.Metadata[tenantHandoffKey].(float64)
	// A DM is chat text (no markdown); a known lead also brings the campaign it answered. DMs carry
	// the same reply cap as a lead's WhatsApp chat (inbox_vera_cap.go).
	capN := salesReplyCap(ctx, t.db, a.TenantID)
	prior := veraDMAnswers(ctx, t.db, a)
	var ld *ent.Lead
	if lid, err := uuid.Parse(conversation); err == nil {
		if l, err := t.db.Lead.Get(ctx, lid); err == nil && l.TenantID == a.TenantID {
			ld = l
		}
	}
	if ld != nil && teamHandlesLead(ld) {
		// A person has taken this lead over: Vera does not answer, the DM waits for them.
		_ = inbox.MergeMetadata(ctx, t.db, a.ID, map[string]any{"vera": "skipped", "vera_handoff_reason": "the team is handling this lead"})
		return true
	}
	if prior >= capN {
		_ = inbox.MergeMetadata(ctx, t.db, a.ID, map[string]any{"vera": "skipped", "vera_handoff_reason": fmt.Sprintf("the assistant has answered %d times", capN)})
		return true
	}
	n := prior + 1
	sales := map[string]any{"channel": platform + "_dm", "reply_number": n, "reply_cap": capN, "closing": n >= capN}
	if ld != nil {
		sales = leadSalesPayload(ctx, t.db, ld, platform+"_dm", n, capN, n >= capN)
	}
	ans, err := postLeadReply(ctx, t.http, t.aiURL, t.aiKey, tn, conversation, text, threshold, "", sales)
	if err != nil {
		// Vera unreachable: the DM stays open for a person, and nothing automatic goes out.
		t.logger.Warn("vera dm reply failed", zap.String("activity", a.ID.String()), zap.Error(err))
		_ = inbox.MergeMetadata(ctx, t.db, a.ID, map[string]any{"vera": "failed", "vera_error": err.Error()})
		return true
	}
	if strings.TrimSpace(ans.Reply) == "" {
		return true
	}
	if !ans.Handoff && n >= capN {
		// The last answer Vera gives here: it ends with the closing block, then a person takes over.
		status, ci := "", tenantCloseInfo(ctx, t.db, a.TenantID)
		if ld != nil {
			status, ci = ld.Status, leadCloseInfo(ctx, t.db, ld)
		}
		var capped bool
		if ans.Reply, capped = capReply(ans.Reply, n, capN, status, tn, ci); capped {
			ans.Handoff, ans.HandoffReason = true, fmt.Sprintf("the assistant answered %d times; the person was sent the booking link and the team's contacts", capN)
		}
	}
	label := "vera"
	if ans.Handoff {
		label = "" // a person answers next: the item stays open
	}
	if err := inbox.Send(inbox.WithHandler(ctx, label), t.db, keys, g, a.TenantID, a, ans.Reply, nil); err != nil {
		t.logger.Warn("vera dm reply not sent", zap.String("activity", a.ID.String()), zap.Error(err))
		_ = inbox.MergeMetadata(ctx, t.db, a.ID, map[string]any{"vera": "not sent", "vera_error": err.Error()})
		return true
	}
	patch := map[string]any{"vera": "answered", "vera_at": time.Now().UTC().Format(time.RFC3339)}
	if ans.Handoff {
		patch["vera"], patch["vera_handoff_reason"] = "handed off", ans.HandoffReason
	}
	if len(ans.ReviewNotes) > 0 {
		patch["vera_review_notes"] = ans.ReviewNotes
	}
	_ = inbox.MergeMetadata(ctx, t.db, a.ID, patch)
	return true
}

// bestLink is {{best_link}} in the automatic answer (Phase 8 step 4): the booking page when the
// person asks to book, meet, visit or register, else the business's public link (profile_link,
// marketingos.ReplyLink). {{booking_link}} and {{profile_link}} keep their fixed meaning.
func bestLink(vars map[string]any, text string) string {
	booking, _ := vars["booking_link"].(string)
	profile, _ := vars["profile_link"].(string)
	if bookingAsk.MatchString(text) && booking != "" {
		return booking
	}
	if profile != "" {
		return profile
	}
	return booking
}
