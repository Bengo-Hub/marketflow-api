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
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// sharedChatHarness is a business on the shared number with a fake assistant and a fake
// notifications-api behind the handler.
type sharedChatHarness struct {
	t      *testing.T
	db     *ent.Client
	h      *WhatsAppAssistantHandler
	tenant uuid.UUID
	digits string // the person's number, as Meta sends it
	n      int
	asked  []map[string]any
	sent   []map[string]any
}

func newSharedChat(t *testing.T, name string) *sharedChatHarness {
	db := openWorkerTestDB(t)
	c := &sharedChatHarness{t: t, db: db, tenant: seedTenant(t, db, name),
		digits: fmt.Sprintf("2547%08d", time.Now().UnixNano()%100000000)}
	seedTenantAdmin(t, db, c.tenant, "owner@example.com")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = db.Activity.Delete().Where(activity.TenantID(c.tenant)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(c.tenant)).Exec(ctx)
		_, _ = db.OutboxEvent.Delete().Where(outboxevent.TenantID(c.tenant)).Exec(ctx)
	})
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		if strings.HasSuffix(r.URL.Path, "/inbox/intent") {
			_ = json.NewEncoder(w).Encode(map[string]any{"intent": "buyer_price", "confidence": 0.9, "injection": 0.01})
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
func (c *sharedChatHarness) write(text string, s waSharedInbound) int {
	c.t.Helper()
	c.n++
	before := c.answers()
	in := waInbound{From: c.digits, WaMessageID: fmt.Sprintf("%s-%d", c.tenant, c.n), Text: text, ContactName: "Njeri"}
	if err := c.h.sharedChat(context.Background(), c.tenant, in, s); err != nil {
		c.t.Fatalf("%q: %v", text, err)
	}
	return c.answers() - before
}

func (c *sharedChatHarness) answers() (n int) {
	for _, m := range c.sent {
		if firstTo(m) == "+"+c.digits {
			n++
		}
	}
	return n
}

func (c *sharedChatHarness) emails() (n int) {
	for _, m := range c.sent {
		if firstTo(m) == "owner@example.com" {
			n++
		}
	}
	return n
}

var canReply = waSharedInbound{Shared: true, CanReply: true}

// Somebody the business does not know becomes its lead, and is answered up to the reply cap; then
// the business is emailed and the assistant stays quiet.
func TestSharedChatAnswersSomebodyNew(t *testing.T) {
	c := newSharedChat(t, "sharednew")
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
func TestSharedChatStaysQuiet(t *testing.T) {
	c := newSharedChat(t, "sharedquiet")
	if n := c.write("how much is the gel?", waSharedInbound{Shared: true}); n != 0 {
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
func TestSharedChatAnswersACustomer(t *testing.T) {
	c := newSharedChat(t, "sharedcustomer")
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
	if err := c.h.markCustomerHandedOff(ctx, who, old, "asked for a person"); err != nil {
		t.Fatal(err)
	}
	if n := c.write("do you have the lotion?", canReply); n != 1 {
		t.Fatalf("answered %d times a week later", n)
	}
}

// A message that is tried again after a failure is on the timeline once.
func TestSharedChatRetryKeepsOneCopy(t *testing.T) {
	c := newSharedChat(t, "sharedretry")
	ctx := context.Background()
	good := c.h.aiURL
	c.h.aiURL = "http://127.0.0.1:1"
	in := waInbound{From: c.digits, WaMessageID: c.tenant.String() + "-retry", Text: "how much is the gel?"}
	if err := c.h.sharedChat(ctx, c.tenant, in, canReply); err == nil {
		t.Fatal("an assistant that cannot be reached must be tried again")
	}
	c.h.aiURL = good
	if err := c.h.sharedChat(ctx, c.tenant, in, canReply); err != nil || c.answers() != 1 {
		t.Fatalf("retry: %v, %d answers", err, c.answers())
	}
	if n, _ := c.db.Activity.Query().Where(activity.TenantID(c.tenant), activity.Direction("inbound"), activity.ActivityType("whatsapp")).Count(ctx); n != 1 {
		t.Fatalf("%d copies on the timeline", n)
	}
}
