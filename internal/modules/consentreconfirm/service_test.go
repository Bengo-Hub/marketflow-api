package consentreconfirm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

func TestLinkRoundTripAndExpiry(t *testing.T) {
	l := NewLinks([]byte("k"))
	id := uuid.New()
	tok := l.Sign(id, time.Now().Add(time.Hour))
	if got, err := l.Open(tok); err != nil || got != id {
		t.Fatalf("open: %v %v", got, err)
	}
	if _, err := l.Open(l.Sign(id, time.Now().Add(-time.Minute))); !errors.Is(err, ErrLink) {
		t.Fatal("an expired link must not open")
	}
	if _, err := NewLinks([]byte("other")).Open(tok); !errors.Is(err, ErrLink) {
		t.Fatal("a link signed with another key must not open")
	}
	if NewLinks(nil) != nil {
		t.Fatal("no key, no links")
	}
}

// The request says who asks, why (the Act), what Yes, No and no answer do, and how to stop.
func TestEmailTextSaysWhyAndHowToStop(t *testing.T) {
	subject, body := EmailText("Jua Kali Salon", "Amina", "your email address", "https://m/consent/x", time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))
	if subject != "Jua Kali Salon: do you want to keep hearing from us?" {
		t.Fatalf("subject %q", subject)
	}
	for _, want := range []string{"Hello Amina,", "Data Protection Act 2019", "https://m/consent/x", "No: you get no more marketing",
		"If you do not answer, your details are not used for ads", "unsubscribe link", "31 December 2026"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if wa := WhatsAppText("Jua Kali Salon", "", time.Now()); strings.Contains(wa, "http") || !strings.Contains(wa, "STOP") {
		t.Fatalf("WhatsApp text has no link and says how to stop: %q", wa)
	}
	// Lists hold what a till typed, so only a real name is greeted (owner, 2027-01-01).
	for first, want := range map[string]string{"AMINA WANJIKU": "Hello Amina,", "Customer 00": "Hello,", "": "Hello,"} {
		if got := hello(first); got != want {
			t.Errorf("%q is greeted %q", first, got)
		}
	}
	if SourceFor(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) != "reconfirmed_2026_12" {
		t.Fatal("source name")
	}
}

type fakeSender struct {
	mu   sync.Mutex
	msgs []notifications.Message
	fail bool
}

func (f *fakeSender) Send(_ context.Context, _ string, m notifications.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("notifications 401")
	}
	f.msgs = append(f.msgs, m)
	return nil
}

func testDB(t *testing.T) (*ent.Client, uuid.UUID) {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Jua Kali Salon").SetSlug("cr-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Lead.Delete().Where(lead.TenantID(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
		_ = db.Close()
	})
	return db, tid
}

func mkContact(t *testing.T, db *ent.Client, tid uuid.UUID, first, email, phone string, meta map[string]any) *ent.Contact {
	t.Helper()
	c := db.Contact.Create().SetTenantID(tid).SetFirstName(first).SetSubscribedEmail(true).SetSubscribedSms(true)
	if email != "" {
		c = c.SetEmail(email).SetEmailNormalized(strings.ToLower(email))
	}
	if phone != "" {
		c = c.SetPhone(phone).SetPhoneSubscriberDigits(lastNine(phone))
	}
	if meta != nil {
		c = c.SetMetadata(meta)
	}
	return c.SaveX(context.Background())
}

// The whole flow on a real database: preview counts, an admin start, a batch send under the cap,
// a Yes that records the source once, and a No that opts the person out.
func TestConsentCheckFlow(t *testing.T) {
	db, tid := testDB(t)
	ctx := context.Background()
	byEmail := mkContact(t, db, tid, "Amina", "amina@example.com", "", nil)
	byEmail2 := mkContact(t, db, tid, "Brian", "brian@example.com", "0711000002", map[string]any{"consent_source": "legacy_unverified"})
	waOnly := mkContact(t, db, tid, "Chao", "", "0711000003", nil)
	mkContact(t, db, tid, "Dora", "", "0711000004", nil) // no email, no window: unreachable
	mkContact(t, db, tid, "Eve", "eve@example.com", "", map[string]any{"consent_source": "website_form"})
	// Chao wrote to the business on WhatsApp an hour ago (an inbound message on their lead).
	l := db.Lead.Create().SetTenantID(tid).SetSource("whatsapp").SetLeadType("customer").SetStatus("new").SetPhone("+254711000003").SaveX(ctx)
	db.Activity.Create().SetTenantID(tid).SetEntityType("lead").SetEntityID(l.ID).SetActivityType("whatsapp").SetDirection("inbound").
		SetBody("hi").SetSource("agent").SetPerformedAt(time.Now().Add(-time.Hour)).ExecX(ctx)

	send := &fakeSender{}
	svc := &Service{DB: db, Notif: send, Links: NewLinks([]byte("test-key")), AppURL: "https://marketflow.codevertexafrica.com",
		Sleep: func(context.Context, time.Duration) {}}
	p, err := svc.Preview(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if p.Eligible != 4 || p.ByEmail != 2 || p.ByWhatsApp != 1 || p.Unreachable != 1 || !p.CanStart {
		t.Fatalf("preview: %+v", p)
	}
	res, err := svc.Start(ctx, tid, "user:admin")
	if err != nil || res.Queued != 3 {
		t.Fatalf("start: %+v %v", res, err)
	}
	if _, err := svc.Start(ctx, tid, "user:admin"); !errors.Is(err, ErrRunning) {
		t.Fatalf("a second start while sending: %v", err)
	}

	// A daily cap of 2 sends two today; the third waits.
	row := db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(ConfigKey).SetConfigValue(`{"daily_cap":2}`).SetConfigType("json").SaveX(ctx)
	t.Cleanup(func() { _ = db.ServiceConfig.DeleteOneID(row.ID).Exec(context.Background()) })
	if n, err := svc.SendDue(ctx, tid); err != nil || n != 2 {
		t.Fatalf("first batch: n=%d err=%v", n, err)
	}
	if n, _ := svc.SendDue(ctx, tid); n != 0 {
		t.Fatal("the daily cap holds the rest")
	}
	db.ServiceConfig.UpdateOneID(row.ID).SetConfigValue(`{"daily_cap":10}`).ExecX(ctx)
	if n, _ := svc.SendDue(ctx, tid); n != 1 {
		t.Fatal("the rest goes once the cap allows")
	}
	if len(send.msgs) != 3 {
		t.Fatalf("sent %d", len(send.msgs))
	}
	var waMsg notifications.Message
	for _, m := range send.msgs {
		if m.Channel == notifications.ChannelWhatsApp {
			waMsg = m
		}
		if m.IdempotencyKey == "" || m.Metadata["kind"] != "consent_reconfirm" {
			t.Fatalf("message: %+v", m)
		}
	}
	if waMsg.WhatsApp == nil || waMsg.WhatsApp.CTAText == "" || !strings.HasPrefix(waMsg.WhatsApp.CTAURL, "https://marketflow.codevertexafrica.com/consent/") ||
		strings.Contains(waMsg.Body, "http") || waMsg.Template != nil {
		t.Fatalf("WhatsApp request: a free-form message with a link button, no template: %+v", waMsg)
	}

	tokenOf := func(c *ent.Contact) string {
		got := db.Contact.GetX(ctx, c.ID)
		r := got.Metadata[MetaKey].(map[string]any)
		exp, _ := time.Parse(time.RFC3339, r["expires_at"].(string))
		return svc.Links.Sign(c.ID, exp)
	}
	if v, err := svc.View(ctx, tokenOf(byEmail)); err != nil || v.Business != "Jua Kali Salon" || v.Answered {
		t.Fatalf("view: %+v %v", v, err)
	}
	if _, err := svc.Answer(ctx, tokenOf(byEmail), "yes"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Answer(ctx, tokenOf(byEmail), "no"); !errors.Is(err, ErrAnswered) {
		t.Fatalf("single use: %v", err)
	}
	got := db.Contact.GetX(ctx, byEmail.ID)
	if src, _ := got.Metadata["consent_source"].(string); !strings.HasPrefix(src, "reconfirmed_") || got.Metadata["consent_channel"] != "email" ||
		!consentRecorded(got.Metadata) || !got.SubscribedEmail {
		t.Fatalf("yes records the source: %v", got.Metadata)
	}
	if _, err := svc.Answer(ctx, tokenOf(byEmail2), "no"); err != nil {
		t.Fatal(err)
	}
	got = db.Contact.GetX(ctx, byEmail2.ID)
	if got.SubscribedEmail || got.SubscribedSms || got.Metadata["opted_out"] == nil || consentRecorded(got.Metadata) {
		t.Fatalf("no opts the person out: %+v", got)
	}
	if v, _ := svc.View(ctx, tokenOf(waOnly)); v.Channel != notifications.ChannelWhatsApp {
		t.Fatalf("channel: %+v", v)
	}
	p, _ = svc.Preview(ctx, tid)
	if p.Progress.Yes != 1 || p.Progress.No != 1 || p.Progress.Sent != 1 || p.Eligible != 1 {
		t.Fatalf("progress: %+v", p)
	}
	if n := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).CountX(ctx); n != 3 {
		t.Fatalf("audit rows %d, want start and two answers", n)
	}
}

// A refused send waits with backoff and stops after max_attempts.
func TestFailedSendBacksOffThenStops(t *testing.T) {
	db, tid := testDB(t)
	ctx := context.Background()
	c := mkContact(t, db, tid, "Amina", "amina@example.com", "", nil)
	now := time.Now().UTC()
	svc := &Service{DB: db, Notif: &fakeSender{fail: true}, Links: NewLinks([]byte("k")), AppURL: "https://m",
		Sleep: func(context.Context, time.Duration) {}, Now: func() time.Time { return now }}
	if _, err := svc.Start(ctx, tid, "user:a"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		_, _ = svc.SendDue(ctx, tid)
		if i < 2 {
			if n, _ := svc.SendDue(ctx, tid); n != 0 {
				t.Fatal("a failed send waits before the next try")
			}
		}
		now = now.Add(3 * time.Hour)
	}
	r := db.Contact.GetX(ctx, c.ID).Metadata[MetaKey].(map[string]any)
	if r["state"] != StateFailed || r["attempts"].(float64) != 3 {
		t.Fatalf("after three tries: %v", r)
	}
	if b := backoff(1); b < 15*time.Minute || b > 18*time.Minute {
		t.Fatalf("backoff(1) = %v", b)
	}
}
