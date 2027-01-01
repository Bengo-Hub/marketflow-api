package worker

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Ask once before selling (owner, 1 January 2027). The WhatsApp box of a form starts ticked, so a
// tick that was only left there lets the business answer the enquiry, not sell on WhatsApp later.
// The assistant's first answer therefore ends with one question and two buttons, and the selling
// steps of a business's own sequences go on WhatsApp only to those who said yes. A "no" also keeps
// WhatsApp broadcasts away (contacts.WhatsAppOffersKey). STOP ends everything, whatever was said.

// keyOffersQuestion is the line that asks; "none" never asks, so selling steps then go by email.
const keyOffersQuestion = "sales.whatsapp_offers_question"

const offersQuestion = "May I also send you offers here now and then? STOP ends them at any time."

const (
	offersYes = "offers:yes:"
	offersNo  = "offers:no:"
	// offersBodyMax is the text Meta takes above reply buttons.
	offersBodyMax = 1024
)

// Words that answer the question when it was the only one in the message.
var (
	offersYesWords = map[string]bool{"yes": true, "yes please": true, "ndio": true, "ndiyo": true}
	offersNoWords  = map[string]bool{"no": true, "no thanks": true, "no thank you": true, "hapana": true}
)

// whatsAppOffers reports whether selling messages may go to this lead on WhatsApp: their own answer,
// else a box they ticked themselves. WhatsApp consent (whatsAppConsent) is checked before it.
func whatsAppOffers(l *ent.Lead) bool {
	if answer := offersAnswered(l); answer != "" {
		return answer == "yes"
	}
	left, _ := l.Metadata[leads.MetaWhatsAppPreselected].(bool)
	return !left
}

// offersAnswered is "yes", "no" or "" while the lead has not answered.
func offersAnswered(l *ent.Lead) string {
	m, _ := l.Metadata[contacts.WhatsAppOffersKey].(map[string]any)
	answer, _ := m["answer"].(string)
	return answer
}

// sellingStep reports whether a sequence step sells: every step except the platform's follow-up to
// the person's own enquiry and the first word of a sequence a new lead starts.
func sellingStep(seq *ent.NurtureSequence, step int) bool {
	if leadresponse.IsDefault(seq) {
		return false
	}
	return step > 0 || seq.TriggerEvent != leadresponse.TriggerLeadCreated
}

// offersLine is the question for this lead, "" when it is not asked: they ticked the box themselves,
// were asked before, or the business switched the question off.
func (h *WhatsAppAssistantHandler) offersLine(ctx context.Context, l *ent.Lead) string {
	left, _ := l.Metadata[leads.MetaWhatsAppPreselected].(bool)
	if !left || !whatsAppConsent(l) || l.Metadata[contacts.WhatsAppOffersKey] != nil {
		return ""
	}
	return offersText(ctx, h.db, l.TenantID)
}

func offersText(ctx context.Context, db *ent.Client, tenantID uuid.UUID) string {
	line := strings.TrimSpace(svcconfig.Value(ctx, db, tenantID, keyOffersQuestion))
	switch strings.ToLower(line) {
	case "":
		return offersQuestion
	case "none":
		return ""
	}
	return line
}

// withOffersQuestion puts the question and its buttons under an answer. An answer too long for
// buttons goes as it is, and the next one asks.
func withOffersQuestion(msg notifications.Message, line string, leadID uuid.UUID) (notifications.Message, bool) {
	body := strings.TrimSpace(msg.Body) + "\n\n" + line
	if line == "" || utf8.RuneCountInString(body) > offersBodyMax {
		return msg, false
	}
	msg.Body = body
	msg.WhatsApp = &notifications.WhatsAppRich{
		Buttons: []notifications.WhatsAppButton{
			{ID: offersYes + leadID.String(), Title: "Yes, send offers"},
			{ID: offersNo + leadID.String(), Title: "No, thanks"},
		},
		FallbackText: body + "\nReply YES or NO.",
	}
	return msg, true
}

// saveOffersAsked remembers that the lead was asked, so nobody is asked twice.
func saveOffersAsked(ctx context.Context, db *ent.Client, l *ent.Lead) error {
	set, err := metakeys.SetIn(contacts.WhatsAppOffersKey, map[string]any{"asked_at": time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	return db.Lead.UpdateOneID(l.ID).Modify(set).Exec(ctx)
}

// offersTap reads a tapped button: the lead it was sent to and the answer.
func offersTap(replyID string) (uuid.UUID, string, bool) {
	for prefix, answer := range map[string]string{offersYes: "yes", offersNo: "no"} {
		if rest, ok := strings.CutPrefix(replyID, prefix); ok {
			id, err := uuid.Parse(rest)
			return id, answer, err == nil
		}
	}
	return uuid.Nil, "", false
}

// tappedLead is the lead whose offers button was tapped, nil when the message is no such tap or
// comes from another number. It is found by its id, so a tap counts after the team took over too.
func (h *WhatsAppAssistantHandler) tappedLead(ctx context.Context, in waInbound) (*ent.Lead, error) {
	id, _, ok := offersTap(in.ReplyID)
	if !ok {
		return nil, nil
	}
	l, err := h.db.Lead.Get(ctx, id)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil || l.Phone == nil {
		return nil, err
	}
	from, err1 := tenantmod.CleanPhone(in.From)
	own, err2 := tenantmod.CleanPhone(*l.Phone)
	if err1 != nil || err2 != nil || from == "" || from != own {
		h.logger.Warn("whatsapp offers answer from another number", zap.String("lead", l.ID.String()))
		return nil, nil
	}
	return l, nil
}

// offersAnswer is what the lead answered to the question, "" when the message is about something else.
func (h *WhatsAppAssistantHandler) offersAnswer(ctx context.Context, in waInbound, l *ent.Lead) string {
	if _, answer, ok := offersTap(in.ReplyID); ok {
		return answer
	}
	if l.Metadata[contacts.WhatsAppOffersKey] == nil || offersAnswered(l) != "" {
		return ""
	}
	return typedOffersAnswer(in.Text, lastSentTo(ctx, h.db, leadTimeline(l)), offersText(ctx, h.db, l.TenantID))
}

// typedOffersAnswer reads a plain yes or no, when the business's last message asked nothing else. A
// "yes" under two questions may mean the other one and is not taken.
func typedOffersAnswer(text, last, line string) string {
	if line == "" || !strings.HasSuffix(strings.TrimSpace(last), line) || strings.Count(last, "?") != strings.Count(line, "?") {
		return ""
	}
	words := strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) }), " ")
	switch {
	case offersYesWords[words]:
		return "yes"
	case offersNoWords[words]:
		return "no"
	}
	return ""
}

// recordOffers keeps the answer on every lead the business has with this number and confirms it.
func (h *WhatsAppAssistantHandler) recordOffers(ctx context.Context, in waInbound, l *ent.Lead, answer string) error {
	set, err := metakeys.SetIn(contacts.WhatsAppOffersKey, map[string]any{"answer": answer, "answered_at": time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	same := lead.ID(l.ID)
	if d := lastNine(in.From); len(d) == 9 {
		same = lead.Or(same, lead.PhoneHasSuffix(d))
	}
	if err := h.db.Lead.Update().Where(lead.TenantID(l.TenantID), same).Modify(set).Exec(ctx); err != nil {
		return err
	}
	h.logger.Info("whatsapp offers answered", zap.String("lead", l.ID.String()), zap.String("answer", answer))
	if h.notif == nil {
		return nil
	}
	text := "Thank you. I will send you offers here now and then. Reply STOP at any time to end them."
	if answer == "no" {
		text = "All right, no offers here. I am still happy to answer your questions."
	}
	ref := "wa-offers-" + in.WaMessageID
	if err := h.notif.Send(ctx, l.TenantID.String(), notifications.Message{
		Channel: notifications.ChannelWhatsApp, Recipient: "+" + strings.TrimPrefix(in.From, "+"), Body: text,
		Metadata:       map[string]string{"source": "marketflow-worker", "kind": "sales_follow_up", "lead_id": l.ID.String()},
		IdempotencyKey: ref,
	}); err != nil {
		return err
	}
	_ = logWhatsAppActivity(ctx, h.db, leadTimeline(l), "outbound", text, ref, nil)
	return nil
}
