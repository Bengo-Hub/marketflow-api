package webhooks

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

// A widget form carries the chat that led to it (22 Dec 2026: "To apply for an attachment" opened
// the course form, and the applicant became a course lead). The chat's stored visitor turns are
// read, so an applicant is never a lead even when the form says nothing; a buyer's lead is linked
// to its chat, so the chat summary shows the contact.
func TestPublicLeadReadsTheWidgetChat(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testWebhooksPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid, other := uuid.New(), uuid.New()
	slug := "pl-" + tid.String()[:8]
	db.Tenant.Create().SetID(tid).SetName("PL " + slug).SetSlug(slug).SetStatus("active").ExecX(ctx)
	db.Tenant.Create().SetID(other).SetName("Other " + slug).SetSlug("o" + slug).SetStatus("active").ExecX(ctx)
	t.Cleanup(func() {
		// Only this test's two tenants' rows.
		for _, id := range []uuid.UUID{tid, other} {
			_, _ = db.ChatSession.Delete().Where(chatsession.TenantID(id)).Exec(ctx)
			_, _ = db.Lead.Delete().Where(lead.TenantID(id)).Exec(ctx)
			_ = db.Tenant.DeleteOneID(id).Exec(ctx)
		}
	})

	chat := func(tenantID uuid.UUID, visitor string) uuid.UUID {
		return db.ChatSession.Create().SetTenantID(tenantID).SetChannel("web_widget").SetMessages([]map[string]any{
			{"role": "user", "content": visitor},
			{"role": "assistant", "content": "Sure."},
		}).SaveX(ctx).ID
	}
	h := NewPublicHandler(db, nil, leads.NewService(db, zap.NewNop()), nil, nil, nil, nil, zap.NewNop())
	r := chi.NewRouter()
	r.Post("/public/leads/{slug}", h.PublicCreateLead)
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/public/leads/"+slug, strings.NewReader(body)))
		return w
	}
	// Each visitor has their own phone, or capture would merge them into one lead.
	form := func(email, phone, session, message string) string {
		return `{"email":"` + email + `","phone":"` + phone + `","first_name":"Oli","source":"vera_widget_enrollment",` +
			`"answers":{"wants":"course_enrollment"},"session_id":"` + session + `","message":"` + message + `"}`
	}

	// The applicant's form says nothing about attachment; the chat does.
	applicant := chat(tid, "To apply for an attachment")
	if w := post(form("oli@example.com", "0712 345 601", applicant.String(), "")); w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"received"`) {
		t.Fatalf("applicant: %d %s", w.Code, w.Body.String())
	}
	// The message the widget sends is read as well, with no chat.
	if w := post(form("ann@example.com", "0712 345 602", "", "Can I get an attachment for 3 months starting on January")); w.Code != http.StatusCreated {
		t.Fatalf("applicant message: %d %s", w.Code, w.Body.String())
	}
	if n := db.Lead.Query().Where(lead.TenantID(tid)).CountX(ctx); n != 0 {
		t.Fatalf("applicants made %d leads", n)
	}

	// A buyer's lead is saved and linked to the chat it came from.
	buyer := chat(tid, "Hi, we can enroll but for part time, kindly advise")
	if w := post(form("david@example.com", "0712 345 603", buyer.String(), "we can enroll but for part time")); w.Code != http.StatusCreated {
		t.Fatalf("buyer: %d %s", w.Code, w.Body.String())
	}
	l := db.Lead.Query().Where(lead.TenantID(tid)).OnlyX(ctx)
	if got := db.ChatSession.GetX(ctx, buyer); got.LeadID == nil || *got.LeadID != l.ID {
		t.Fatal("the buyer's chat is linked to the lead")
	}
	if msg, _ := l.Metadata["chat_message"].(string); msg != "we can enroll but for part time" {
		t.Fatalf("the widget message is kept on the lead: %q", msg)
	}

	// A recruit's "interested in joining your team" is a lead (a Forever Living business).
	recruit := chat(tid, "I'm interested in joining your team")
	if w := post(form("rita@example.com", "0712 345 604", recruit.String(), "interested in joining your team")); w.Code != http.StatusCreated || strings.Contains(w.Body.String(), `"received"`) {
		t.Fatalf("recruit: %d %s", w.Code, w.Body.String())
	}

	// Someone the business already knows fills in the form that promises a total: the chat waits for
	// an answer, so the business is told. A new person's form does not, the new-lead alert covers it.
	if db.ChatSession.GetX(ctx, buyer).Metadata["handoff_at"] != nil {
		t.Fatal("a new lead has its own alert")
	}
	db.Tenant.UpdateOneID(tid).SetBusinessType("retail").ExecX(ctx)
	again := chat(tid, "Do you deliver to Kisumu?")
	if w := post(`{"email":"david@example.com","phone":"0712 345 603","first_name":"David","source":"vera_widget_next_step",` +
		`"whatsapp_consent":false,"whatsapp_preselected":true,` + // the box was ticked, David emptied it
		`"answers":{"step":"price_and_delivery","wants":"school shoes, Kisumu"},"session_id":"` + again.String() + `"}`); w.Code != http.StatusCreated {
		t.Fatalf("known person: %d %s", w.Code, w.Body.String())
	}
	if m := db.Lead.GetX(ctx, l.ID).Metadata; m["whatsapp_consent"] != false || m[leads.MetaWhatsAppRefusedAt] == nil {
		t.Fatalf("an emptied WhatsApp box is a no: %v", m)
	}
	waiting := db.ChatSession.GetX(ctx, again)
	if q, _ := waiting.Metadata["handoff_question"].(string); waiting.Metadata["handoff_at"] == nil || waiting.Escalations != 1 ||
		!strings.Contains(q, "Send the total with delivery") || !strings.Contains(q, "school shoes, Kisumu") {
		t.Fatalf("the promise reached nobody: %v", waiting.Metadata)
	}

	// Another tenant's chat id is never read or linked.
	foreign := chat(other, "To apply for an attachment")
	if w := post(form("eve@example.com", "0712 345 605", foreign.String(), "")); w.Code != http.StatusCreated {
		t.Fatalf("foreign chat: %d %s", w.Code, w.Body.String())
	}
	if n := db.Lead.Query().Where(lead.TenantID(tid)).CountX(ctx); n != 3 {
		t.Fatalf("another tenant's chat neither blocks nor links a lead: %d leads", n)
	}
	if db.ChatSession.GetX(ctx, foreign).LeadID != nil {
		t.Fatal("another tenant's chat is never linked")
	}
}
