package contacts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

// A person who emptied the WhatsApp box of a form is marked on the audience list whatever way their
// number is written there; nobody else is, and a later yes takes the mark away.
func TestReachNamesWhoRefusedWhatsApp(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	tid, other := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{tid, other} {
		seedTenant(t, client, id)
		t.Cleanup(func() {
			_, _ = client.Contact.Delete().Where(contact.TenantID(id)).Exec(context.Background())
			_, _ = client.Lead.Delete().Where(lead.TenantID(id)).Exec(context.Background())
		})
	}
	mkLead := func(tenant uuid.UUID, phone string, meta map[string]any) uuid.UUID {
		l, err := client.Lead.Create().SetTenantID(tenant).SetSource("website").SetStatus("new").SetPhone(phone).SetMetadata(meta).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return l.ID
	}
	mkContact := func(phone string) {
		if _, err := client.Contact.Create().SetTenantID(tid).SetContactType("customer").SetLifecycleStage("lead").SetPhone(phone).SetSubscribedSms(true).
			SetPhoneSubscriberDigits(nationalSubscriberDigits(phone)).SetMetadata(map[string]any{}).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	no := map[string]any{WhatsAppRefusedKey: "2026-12-31T11:00:00Z", "whatsapp_consent": false}
	refused := mkLead(tid, "0712 345 001", no)
	mkLead(tid, "+254712345002", map[string]any{"whatsapp_consent": true})
	mkLead(tid, "+254712345003", map[string]any{WhatsAppRefusedKey: nil})
	mkLead(other, "+254712345004", no) // another business's answer
	// Answers to "may I also send you offers here": a no counts for broadcasts, a yes and an open
	// question do not.
	offers := func(answer string) map[string]any {
		return map[string]any{"whatsapp_consent": true, WhatsAppOffersKey: map[string]any{"asked_at": "2027-01-01T10:00:00Z", "answer": answer}}
	}
	mkLead(tid, "+254712345005", offers("no"))
	mkLead(tid, "+254712345006", offers("yes"))
	mkLead(tid, "+254712345007", map[string]any{"whatsapp_consent": true, WhatsAppOffersKey: map[string]any{"asked_at": "2027-01-01T10:00:00Z"}})
	for _, p := range []string{"+254712345001", "+254712345002", "+254712345003", "+254712345004", "+254712345005", "+254712345006", "+254712345007"} {
		mkContact(p)
	}

	h := NewHandler(svc, zap.NewNop())
	list := func() map[string]bool {
		t.Helper()
		w := httptest.NewRecorder()
		h.ReachInternal(w, httptest.NewRequest(http.MethodGet, "/api/v1/internal/contacts/reach?tenant_id="+tid.String(), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		var out struct {
			Data []struct {
				Phone   string `json:"phone"`
				Refused *bool  `json:"whatsapp_refused"`
				SMS     bool   `json:"subscribed_sms"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, r := range out.Data {
			if r.Refused == nil || !r.SMS {
				t.Errorf("%s: refused %v, SMS %v (an SMS may still go)", r.Phone, r.Refused, r.SMS)
				continue
			}
			got[r.Phone] = *r.Refused
		}
		return got
	}
	got := list()
	if len(got) != 7 || !got["+254712345001"] || got["+254712345002"] || got["+254712345003"] || got["+254712345004"] ||
		!got["+254712345005"] || got["+254712345006"] || got["+254712345007"] {
		t.Fatalf("refused WhatsApp: %v", got)
	}
	if err := client.Lead.UpdateOneID(refused).SetMetadata(map[string]any{"whatsapp_consent": true}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if got := list(); got["+254712345001"] {
		t.Fatal("a later yes still counts as a no")
	}
}
