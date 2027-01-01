package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
)

func TestTypedOffersAnswer(t *testing.T) {
	alone := "The course is KES 5,000.\n\n" + offersQuestion
	two := "Which town do you live in?\n\n" + offersQuestion
	for _, c := range []struct{ text, last, line, want string }{
		{"YES", alone, offersQuestion, "yes"},
		{"Yes please 🙏", alone, offersQuestion, "yes"},
		{"ndio", alone, offersQuestion, "yes"},
		{"No, thanks.", alone, offersQuestion, "no"},
		{"Yes", two, offersQuestion, ""}, // may answer the town question
		{"yes how much is delivery", alone, offersQuestion, ""},
		{"yes", "The course is KES 5,000.", offersQuestion, ""},
		{"yes", alone, "", ""},
	} {
		if got := typedOffersAnswer(c.text, c.last, c.line); got != c.want {
			t.Errorf("%q after %q: %q, want %q", c.text, c.last, got, c.want)
		}
	}
}

func TestWithOffersQuestion(t *testing.T) {
	id := uuid.New()
	msg, asked := withOffersQuestion(notifications.Message{Body: "It is KES 5,000."}, offersQuestion, id)
	if !asked || msg.WhatsApp == nil || len(msg.WhatsApp.Buttons) != 2 || !strings.HasSuffix(msg.Body, offersQuestion) {
		t.Fatalf("question and buttons: %+v", msg)
	}
	for _, b := range msg.WhatsApp.Buttons {
		if got, _, ok := offersTap(b.ID); !ok || got != id || len(b.Title) > 20 {
			t.Errorf("button %+v", b)
		}
	}
	if msg, asked := withOffersQuestion(notifications.Message{Body: strings.Repeat("a", offersBodyMax)}, offersQuestion, id); asked || msg.WhatsApp != nil {
		t.Error("an answer too long for buttons goes as it is")
	}
	if _, asked := withOffersQuestion(notifications.Message{Body: "Hi"}, "", id); asked {
		t.Error("nothing to ask")
	}
}

func TestSellingStepAndOffers(t *testing.T) {
	own := &ent.NurtureSequence{TriggerEvent: "order.delivered"}
	welcome := &ent.NurtureSequence{TriggerEvent: leadresponse.TriggerLeadCreated}
	inherited := &ent.NurtureSequence{TriggerEvent: leadresponse.TriggerLeadCreated, Scope: "platform", Metadata: map[string]any{leadresponse.TemplateFlag: true}}
	for _, c := range []struct {
		name string
		seq  *ent.NurtureSequence
		step int
		want bool
	}{
		{"own sequence", own, 0, true},
		{"first word to a new lead", welcome, 0, false},
		{"later step", welcome, 1, true},
		{"the platform's follow-up", inherited, 2, false},
	} {
		if got := sellingStep(c.seq, c.step); got != c.want {
			t.Errorf("%s: selling %v", c.name, got)
		}
	}
	left := leads.MetaWhatsAppPreselected
	for _, c := range []struct {
		name string
		meta map[string]any
		want bool
	}{
		{"ticked by hand", map[string]any{"whatsapp_consent": true}, true},
		{"left ticked", map[string]any{left: true}, false},
		{"asked, no answer", map[string]any{left: true, contacts.WhatsAppOffersKey: map[string]any{"asked_at": "x"}}, false},
		{"said yes", map[string]any{left: true, contacts.WhatsAppOffersKey: map[string]any{"answer": "yes"}}, true},
		{"ticked by hand, then no", map[string]any{contacts.WhatsAppOffersKey: map[string]any{"answer": "no"}}, false},
	} {
		if got := whatsAppOffers(&ent.Lead{Metadata: c.meta}); got != c.want {
			t.Errorf("%s: offers %v", c.name, got)
		}
	}
}

// A lead whose WhatsApp box was only left ticked is asked once, under the first answer. Until they
// say yes, a selling step of the business's own sequence goes by email; afterwards on WhatsApp.
func TestOffersAreAskedOnce(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "offers-once")
	cleanupNurture(t, db, tid)
	suffix := fmt.Sprintf("7%08d", time.Now().UnixNano()%100000000)
	l, err := db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SetEmail("lead@example.com").SetPhone("+254" + suffix).
		SetMetadata(map[string]any{"first_reply_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "whatsapp_consent": true, leads.MetaWhatsAppPreselected: true}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := db.NurtureSequence.Create().SetTenantID(tid).SetName("Offers").SetTriggerEvent("order.delivered").SetActive(true).
		SetSteps([]map[string]any{{"delay_hours": 0, "channel": "whatsapp", "body": "New stock is in."}, {"delay_hours": 0, "channel": "whatsapp", "body": "Ten percent off today."}}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e, err := db.NurtureEnrollment.Create().SetTenantID(tid).SetSequenceID(seq.ID).SetLeadID(l.ID).SetCurrentStep(0).SetStatus("active").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/intent") {
			_ = json.NewEncoder(w).Encode(map[string]any{"intent": "buyer_price", "confidence": 0.9, "injection": 0.01})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"reply": "It is KES 5,000. Which town are you in?"})
	}))
	defer ai.Close()
	notif, sent := captureNotifications(t)
	h := &WhatsAppAssistantHandler{db: db, http: http.DefaultClient, logger: zap.NewNop(), aiURL: ai.URL, aiKey: "k", notif: notif}
	steps := &NurtureStepHandler{db: db, notif: notif, logger: zap.NewNop()}
	write := func(id, text, tap string) map[string]any {
		t.Helper()
		before := len(sent())
		if ok, err := h.handleLeadReply(ctx, waInbound{From: "254" + suffix, WaMessageID: id + suffix, Text: text, ReplyID: tap}); !ok || err != nil {
			t.Fatalf("%s: %v %v", text, ok, err)
		}
		if got := sent(); len(got) == before+1 {
			return got[before]
		}
		t.Fatalf("%s: %d messages, want one more than %d", text, len(sent()), before)
		return nil
	}
	step := func() map[string]any {
		t.Helper()
		cur, _ := db.NurtureEnrollment.Get(ctx, e.ID)
		if err := steps.Handle(ctx, stepEnvelope(cur)); err != nil {
			t.Fatal(err)
		}
		got := sent()
		return got[len(got)-1]
	}
	buttons := func(m map[string]any) []any {
		meta, _ := m["metadata"].(map[string]any)
		b, _ := meta["interactive_buttons"].([]any)
		return b
	}

	first := write("a", "How much is it?", "")
	if !strings.HasSuffix(dataBody(first), offersQuestion) || len(buttons(first)) != 2 {
		t.Fatalf("the first answer asks with two buttons: %+v", first)
	}
	if m := step(); m["channel"] != "email" {
		t.Fatalf("no yes yet, so the offer goes by email: %+v", m)
	}
	if second := write("b", "Nairobi", ""); strings.Contains(dataBody(second), offersQuestion) || len(buttons(second)) != 0 {
		t.Fatalf("asked twice: %+v", second)
	}
	// The tap counts after the team took the chat over, and the assistant stays out of it.
	set, err := metakeys.Set(map[string]any{"sales_handoff_at": time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Lead.UpdateOneID(l.ID).Modify(set).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	yes := write("c", "Yes, send offers", offersYes+l.ID.String())
	if !strings.Contains(dataBody(yes), "STOP") || strings.Contains(dataBody(yes), "5,000") {
		t.Fatalf("the yes is confirmed with the way out: %+v", yes)
	}
	got, _ := db.Lead.Get(ctx, l.ID)
	if offersAnswered(got) != "yes" || got.Metadata[contacts.WhatsAppOffersKey].(map[string]any)["asked_at"] == nil || got.Metadata["whatsapp_consent"] != true {
		t.Fatalf("the answer stands beside the question: %+v", got.Metadata)
	}
	if m := step(); m["channel"] != "whatsapp" {
		t.Fatalf("after the yes the offer goes on WhatsApp: %+v", m)
	}
	write("d", "No, thanks", offersNo+l.ID.String())
	got, _ = db.Lead.Get(ctx, l.ID)
	if offersAnswered(got) != "no" || !whatsAppConsent(got) {
		t.Fatalf("a later no ends the offers, not the answers: %+v", got.Metadata)
	}
}
