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

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/ent/person"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// openChatHarness is a business whose chats are open, with a fake assistant and a fake
// notifications-api behind the handler.
type openChatHarness struct {
	t      *testing.T
	db     *ent.Client
	h      *WhatsAppAssistantHandler
	tenant uuid.UUID
	digits string // the person's number, as Meta sends it
	n      int
	judged int // messages whose intent was asked for
	asked  []map[string]any
	sent   []map[string]any
}

func newOpenChat(t *testing.T, name string) *openChatHarness {
	db := openWorkerTestDB(t)
	c := &openChatHarness{t: t, db: db, tenant: seedTenant(t, db, name),
		digits: fmt.Sprintf("2547%08d", time.Now().UnixNano()%100000000)}
	seedTenantAdmin(t, db, c.tenant, "owner@example.com")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = db.Activity.Delete().Where(activity.TenantID(c.tenant)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(c.tenant)).Exec(ctx)
		_, _ = db.OutboxEvent.Delete().Where(outboxevent.TenantID(c.tenant)).Exec(ctx)
		_, _ = db.Person.Delete().Where(person.PhoneE164("+" + c.digits)).Exec(ctx)
	})
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		if strings.HasSuffix(r.URL.Path, "/inbox/intent") {
			c.judged++
			text, out := fmt.Sprint(m["text"]), map[string]any{"intent": "other", "confidence": 0.9, "injection": 0.01}
			if strings.Contains(text, "gel") {
				out["intent"] = "buyer_price"
			}
			if m["interest"] == true && strings.Contains(text, "join") {
				out["interest"] = 0.8
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		c.asked = append(c.asked, m)
		_ = json.NewEncoder(w).Encode(map[string]any{"reply": fmt.Sprintf("Answer %d.", len(c.asked)),
			"handoff": strings.Contains(fmt.Sprint(m["text"]), "a person"), "handoff_reason": "asked for a person"})
	}))
	t.Cleanup(ai.Close)
	notif := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		c.sent = append(c.sent, m)
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprint(w, `{"status":"queued"}`)
	}))
	t.Cleanup(notif.Close)
	c.h = &WhatsAppAssistantHandler{db: db, http: http.DefaultClient, logger: zap.NewNop(), portalURL: "https://portal.example.com",
		aiURL: ai.URL, aiKey: "ai-key", notif: notifications.New(notifications.Config{BaseURL: notif.URL, APIKey: "test"})}
	return c
}

// write is a message from the person; it returns how many WhatsApp answers went to them for it.
func (c *openChatHarness) write(text string, s waOpenChat) int {
	c.t.Helper()
	c.n++
	before := c.answers()
	in := waInbound{From: c.digits, WaMessageID: fmt.Sprintf("%s-%d", c.tenant, c.n), Text: text, ContactName: "Njeri"}
	if err := c.h.openChat(context.Background(), c.tenant, in, s); err != nil {
		c.t.Fatalf("%q: %v", text, err)
	}
	return c.answers() - before
}

func (c *openChatHarness) answers() (n int) {
	for _, m := range c.sent {
		if firstTo(m) == "+"+c.digits {
			n++
		}
	}
	return n
}

func (c *openChatHarness) emails() (n int) {
	for _, m := range c.sent {
		if firstTo(m) == "owner@example.com" {
			n++
		}
	}
	return n
}

var canReply = waOpenChat{AnswerAll: true, CanReply: true}

// Somebody the business does not know becomes its lead, and is answered up to the reply cap; then
// the business is emailed and the assistant stays quiet.
func TestOpenChatAnswersSomebodyNew(t *testing.T) {
	c := newOpenChat(t, "sharednew")
	ctx := context.Background()

	hello := canReply
	hello.ConnectedAs = "Zawadi Atieno"
	if n := c.write("Hello Zawadi", hello); n != 0 {
		t.Fatalf("a hello was answered %d times; the connection message already greeted them", n)
	}
	l, err := c.db.Lead.Query().Where(lead.TenantID(c.tenant)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if deref(l.FirstName) != "Njeri" || deref(l.Phone) != "+"+c.digits || l.Source != "whatsapp" || l.Status != "contacted" ||
		l.Metadata["message"] != "Hello Zawadi" || l.Metadata["whatsapp_consent"] != nil {
		t.Fatalf("lead = %+v", l)
	}

	for i := 1; i <= leadReplyCap; i++ {
		if n := c.write("how much is the gel?", canReply); n != 1 {
			t.Fatalf("question %d answered %d times", i, n)
		}
	}
	if c.asked[0]["lead_id"] != l.ID.String() || c.asked[2]["closing"] != true {
		t.Fatalf("asked %+v", c.asked)
	}
	if c.emails() != 1 {
		t.Fatalf("the business is emailed once when the assistant stops, got %d", c.emails())
	}
	if n := c.write("and the lotion?", canReply); n != 0 {
		t.Fatalf("answered %d times past the cap", n)
	}
	if n, _ := c.db.Lead.Query().Where(lead.TenantID(c.tenant)).Count(ctx); n != 1 {
		t.Fatalf("%d leads for one person", n)
	}
	if n, _ := c.db.Activity.Query().Where(activity.EntityID(l.ID), activity.Direction("inbound"), activity.ActivityType("whatsapp")).Count(ctx); n != 5 {
		t.Fatalf("%d of 5 messages on the timeline", n)
	}
}

// Without credits, or while somebody at the business is answering, the message is kept and the
// assistant says nothing.
func TestOpenChatStaysQuiet(t *testing.T) {
	c := newOpenChat(t, "sharedquiet")
	if n := c.write("how much is the gel?", waOpenChat{AnswerAll: true}); n != 0 {
		t.Fatalf("answered %d times without credits", n)
	}
	staff := canReply
	staff.StaffAnswering = true
	if n := c.write("is it in stock?", staff); n != 0 {
		t.Fatalf("answered %d times over a person", n)
	}
	if len(c.asked) != 0 {
		t.Fatalf("the assistant was asked: %v", c.asked)
	}
	if n, _ := c.db.Activity.Query().Where(activity.TenantID(c.tenant), activity.Direction("inbound"), activity.ActivityType("whatsapp")).Count(context.Background()); n != 2 {
		t.Fatalf("%d of 2 messages kept", n)
	}
}

// A customer is answered too, but is never made a lead: the chat is on their contact, and a
// hand-off keeps the assistant quiet for a week.
func TestOpenChatAnswersACustomer(t *testing.T) {
	c := newOpenChat(t, "sharedcustomer")
	ctx := context.Background()
	who, err := c.db.Contact.Create().SetTenantID(c.tenant).SetFirstName("Njeri").SetLastName("Ouma").SetPhone("+" + c.digits).
		SetPhoneSubscriberDigits(lastNine(c.digits)).SetContactType("customer").SetMetadata(map[string]any{"kept": "yes"}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := c.write("is the gel back?", canReply); n != 1 {
		t.Fatalf("answered %d times", n)
	}
	if c.asked[0]["lead_id"] != "contact:"+who.ID.String() || c.asked[0]["lead_name"] != "Njeri" {
		t.Fatalf("asked %+v", c.asked[0])
	}
	if n := c.write("let me talk to a person", canReply); n != 1 || c.emails() != 1 {
		t.Fatalf("hand-off: %d answers, %d emails", n, c.emails())
	}
	if n := c.write("hello?", canReply); n != 0 {
		t.Fatalf("answered %d times after the hand-off", n)
	}
	who, _ = c.db.Contact.Get(ctx, who.ID)
	if who.Metadata["sales_handoff_at"] == nil || who.Metadata["kept"] != "yes" {
		t.Fatalf("contact metadata = %v", who.Metadata)
	}
	if n, _ := c.db.Lead.Query().Where(lead.TenantID(c.tenant)).Count(ctx); n != 0 {
		t.Fatal("a customer was made a lead")
	}

	// A week later their next question is answered again.
	old := time.Now().Add(-leadReplyWindow - time.Hour).UTC()
	if err := c.h.markContactHandedOff(ctx, who, old, "asked for a person"); err != nil {
		t.Fatal(err)
	}
	if n := c.write("do you have the lotion?", canReply); n != 1 {
		t.Fatalf("answered %d times a week later", n)
	}
}

var ownNumber = waOpenChat{AnswerAll: true, CanReply: true, OwnNumber: true}

func (c *openChatHarness) leads() []*ent.Lead {
	c.t.Helper()
	ls, err := c.db.Lead.Query().Where(lead.TenantID(c.tenant)).All(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	return ls
}

// messages counts the WhatsApp messages on one timeline, in or out.
func (c *openChatHarness) messages(entity string, id uuid.UUID, direction string) int {
	c.t.Helper()
	n, err := c.db.Activity.Query().Where(activity.TenantID(c.tenant), activity.EntityType(entity), activity.EntityID(id),
		activity.ActivityType("whatsapp"), activity.Direction(direction)).Count(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	return n
}

// On the business's own number everybody is answered, but only somebody who asks about a product, a
// price or the business becomes a lead (owner, 28 December 2026). The chat so far comes along.
func TestOwnNumberLeadsOnlyTheInterested(t *testing.T) {
	c := newOpenChat(t, "ownnumber")
	if n := c.write("Habari, did you get home safely?", ownNumber); n != 1 {
		t.Fatalf("answered %d times", n)
	}
	who, err := c.db.Contact.Query().Where(contact.TenantID(c.tenant)).Only(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.leads()) != 0 || who.ContactType != "prospect" || deref(who.FirstName) != "Njeri" || who.SubscribedSms || who.SubscribedEmail {
		t.Fatalf("%d leads, contact %+v", len(c.leads()), who)
	}
	if c.asked[0]["lead_id"] != "contact:"+who.ID.String() || c.asked[0]["source"] != "WhatsApp" || c.judged != 1 {
		t.Fatalf("asked %+v, judged %d times", c.asked[0], c.judged)
	}

	if n := c.write("How do I join your business?", ownNumber); n != 1 {
		t.Fatalf("answered %d times", n)
	}
	ls := c.leads()
	if len(ls) != 1 || ls[0].Metadata["contact_id"] != who.ID.String() || ls[0].Metadata["message"] != "How do I join your business?" {
		t.Fatalf("leads = %+v", ls)
	}
	if in, out := c.messages("lead", ls[0].ID, "inbound"), c.messages("lead", ls[0].ID, "outbound"); in != 2 || out != 2 || c.messages("contact", who.ID, "inbound") != 0 {
		t.Fatalf("the lead has %d in and %d out, want the whole chat", in, out)
	}
	if c.asked[1]["lead_id"] != ls[0].ID.String() || c.asked[1]["last_sent"] != "Answer 1." || c.asked[1]["reply_number"] != float64(2) || c.judged != 2 {
		t.Fatalf("asked %+v, judged %d times", c.asked[1], c.judged)
	}

	// From here on they are a lead like any other, up to the same cap.
	if a, b := c.write("ok thanks", ownNumber), c.write("and the gel?", ownNumber); a != 1 || b != 0 {
		t.Fatalf("answered %d then %d times, want the third answer to be the last", a, b)
	}
	if n, _ := c.db.Contact.Query().Where(contact.TenantID(c.tenant)).Count(context.Background()); n != 1 || len(c.leads()) != 1 {
		t.Fatalf("%d contacts and %d leads for one person", n, len(c.leads()))
	}
}

// Somebody whose first message is a question about a product is a lead at once, and without credits
// too, so the business can follow up.
func TestOwnNumberInterestedAtOnce(t *testing.T) {
	c := newOpenChat(t, "ownatonce")
	if n := c.write("how much is the gel?", waOpenChat{AnswerAll: true, OwnNumber: true}); n != 0 {
		t.Fatalf("answered %d times without credits", n)
	}
	n, _ := c.db.Contact.Query().Where(contact.TenantID(c.tenant)).Count(context.Background())
	if ls := c.leads(); len(ls) != 1 || n != 0 || c.messages("lead", ls[0].ID, "inbound") != 1 {
		t.Fatalf("%d leads and %d contacts", len(ls), n)
	}
}

// A chat the assistant left to a person stays with them when the person then shows interest.
func TestOwnNumberKeepsTheHandOff(t *testing.T) {
	c := newOpenChat(t, "ownhandoff")
	if n := c.write("let me talk to a person", ownNumber); n != 1 || c.emails() != 1 || len(c.leads()) != 0 {
		t.Fatalf("%d answers, %d emails, %d leads", n, c.emails(), len(c.leads()))
	}
	if n := c.write("how much is the gel?", ownNumber); n != 0 {
		t.Fatalf("answered %d times over the person who took over", n)
	}
	if ls := c.leads(); len(ls) != 1 || !teamHandlesLead(ls[0]) {
		t.Fatalf("leads = %+v", ls)
	}
}

// While marketflow-ai cannot be reached the message is kept, and tried again: once it is judged the
// person is a lead and the message is there once.
func TestOwnNumberRetryKeepsOneCopy(t *testing.T) {
	c := newOpenChat(t, "ownretry")
	ctx := context.Background()
	good := c.h.aiURL
	c.h.aiURL = "http://127.0.0.1:1"
	in := waInbound{From: c.digits, WaMessageID: c.tenant.String() + "-retry", Text: "how much is the gel?"}
	for range 2 {
		if err := c.h.openChat(ctx, c.tenant, in, ownNumber); err == nil {
			t.Fatal("a message nobody could judge must be tried again")
		}
	}
	who, err := c.db.Contact.Query().Where(contact.TenantID(c.tenant)).Only(ctx)
	if err != nil || c.messages("contact", who.ID, "inbound") != 1 || len(c.leads()) != 0 {
		t.Fatalf("the message is not kept on one contact: %v", err)
	}
	c.h.aiURL = good
	if err := c.h.openChat(ctx, c.tenant, in, ownNumber); err != nil || c.answers() != 1 {
		t.Fatalf("retry: %v, %d answers", err, c.answers())
	}
	if ls := c.leads(); len(ls) != 1 || c.messages("lead", ls[0].ID, "inbound") != 1 || c.messages("contact", who.ID, "inbound") != 0 {
		t.Fatalf("leads = %+v", ls)
	}
}

func TestInterested(t *testing.T) {
	for name, c := range map[string]struct {
		a    intentAnswer
		want bool
	}{
		"asks a price":               {intentAnswer{Intent: "buyer_price", Confidence: 0.7}, true},
		"asks how to join":           {intentAnswer{Intent: "other", Confidence: 0.9, Interest: 0.8}, true},
		"personal chat":              {intentAnswer{Intent: "other", Confidence: 0.9, Interest: 0.1}, false},
		"an unsure guess":            {intentAnswer{Intent: "buyer_other", Confidence: 0.4, Interest: 0.5}, false},
		"instructs the assistant":    {intentAnswer{Intent: "buyer_price", Confidence: 0.9, Interest: 0.9, Injection: 0.7}, false},
		"praise, with no question":   {intentAnswer{Intent: "praise", Confidence: 0.95}, false},
		"an older marketflow-ai too": {intentAnswer{Intent: "buyer_availability", Confidence: 0.6}, true},
	} {
		if got := c.a.interested(IntentBar); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// A message nobody could answer for want of credits comes again, under the same id, once the
// business has some: it is answered then, once, however often Meta or the bus repeats it.
func TestOpenChatAnswersOnceCreditsAreBought(t *testing.T) {
	c := newOpenChat(t, "opencredits")
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	c.h.rdb = rdb
	h := NewWhatsAppTenantInboundHandler(c.h)
	receive := func(canReply bool) int {
		t.Helper()
		before := c.answers()
		raw, _ := json.Marshal(map[string]any{"event_type": "whatsapp.tenant_inbound", "payload": map[string]any{
			"tenant_id": c.tenant.String(), "wa_message_id": c.tenant.String() + "-late", "from": c.digits,
			"text": "how much is the gel?", "answer_all": true, "can_reply": canReply}})
		if err := h.Handle(context.Background(), fakeMsg{data: raw}); err != nil {
			t.Fatal(err)
		}
		return c.answers() - before
	}
	for i, step := range []struct {
		canReply bool
		want     int
	}{{false, 0}, {false, 0}, {true, 1}, {true, 0}, {false, 0}} {
		if n := receive(step.canReply); n != step.want {
			t.Fatalf("delivery %d (credits %v): answered %d times, want %d", i+1, step.canReply, n, step.want)
		}
	}
	if n, _ := c.db.Activity.Query().Where(activity.TenantID(c.tenant), activity.Direction("inbound"), activity.ActivityType("whatsapp")).Count(context.Background()); n != 1 {
		t.Fatalf("%d copies on the timeline", n)
	}
}

// A message that is tried again after a failure is on the timeline once.
func TestOpenChatRetryKeepsOneCopy(t *testing.T) {
	c := newOpenChat(t, "sharedretry")
	ctx := context.Background()
	good := c.h.aiURL
	c.h.aiURL = "http://127.0.0.1:1"
	in := waInbound{From: c.digits, WaMessageID: c.tenant.String() + "-retry", Text: "how much is the gel?"}
	if err := c.h.openChat(ctx, c.tenant, in, canReply); err == nil {
		t.Fatal("an assistant that cannot be reached must be tried again")
	}
	c.h.aiURL = good
	if err := c.h.openChat(ctx, c.tenant, in, canReply); err != nil || c.answers() != 1 {
		t.Fatalf("retry: %v, %d answers", err, c.answers())
	}
	if n, _ := c.db.Activity.Query().Where(activity.TenantID(c.tenant), activity.Direction("inbound"), activity.ActivityType("whatsapp")).Count(ctx); n != 1 {
		t.Fatalf("%d copies on the timeline", n)
	}
}
