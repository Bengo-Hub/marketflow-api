package contacts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
)

// A registry owner signs up by phone (auth-api mints a placeholder email), gives a real email
// later, never touches the marketing box, then turns marketing off: Jedidah's case, 31 December 2026.
func TestUpsertFillsDetailsAndKeepsOptOut(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	tid := uuid.New()
	seedTenant(t, client, tid)
	t.Cleanup(func() { _, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(context.Background()) })
	h := NewHandler(svc, zap.NewNop())
	phone := "+25471" + digits4() + "051"
	post := func(body map[string]any) {
		t.Helper()
		body["tenant_id"], body["phone"], body["source"] = tid, phone, "hadia"
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		h.UpsertByPhone(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw)))
		if rec.Code != http.StatusOK {
			t.Fatalf("upsert: %d %s", rec.Code, rec.Body)
		}
	}
	get := func() (email string, mail, sms ChannelMarketing, meta map[string]any) {
		t.Helper()
		c, err := client.Contact.Query().Where(contact.TenantID(tid)).Only(ctx)
		if err != nil {
			t.Fatal(err)
		}
		mail, sms = MarketingOf(c, true)
		return deref(c.Email), mail, sms, c.Metadata
	}

	post(map[string]any{"email": "p254" + suffix4() + "@placeholder.local", "first_name": "Jedidah"})
	real := "jed" + suffix4() + "@example.com"
	post(map[string]any{"email": real, "first_name": "Jed"})
	if e, _, _, _ := get(); e == real {
		t.Fatal("a service that did not check the details must not change them")
	}
	post(map[string]any{"email": real, "first_name": "Jed", "fill_missing": true})
	e, mail, sms, meta := get()
	if e != real || mail.Basis != BasisDefault || sms.Basis != BasisDefault || meta["consent_source"] != nil {
		t.Fatalf("email %q, mail %+v, sms %+v, meta %v", e, mail, sms, meta)
	}
	post(map[string]any{"email": "other@example.com", "fill_missing": true})
	if e, _, _, _ := get(); e != real {
		t.Fatalf("a real email was replaced: %q", e)
	}

	post(map[string]any{"opted_out": true, "subscribed_email": false, "subscribed_sms": false})
	if _, mail, sms, _ := get(); mail.Basis != BasisTurnedOff || sms.Basis != BasisTurnedOff {
		t.Fatalf("the opt-out was not kept: %+v %+v", mail, sms)
	}
	// Terms acceptance never undoes it; a fresh tick does.
	post(map[string]any{"subscribed_email": true, "subscribed_sms": true})
	if _, mail, sms, _ := get(); mail.Greetings || sms.Greetings {
		t.Fatal("terms acceptance undid an opt-out")
	}
	post(map[string]any{"subscribed_email": true, "subscribed_sms": true, "explicit_opt_in": true})
	if _, mail, sms, _ := get(); mail.Basis != BasisAgreed || sms.Basis != BasisAgreed {
		t.Fatalf("a fresh tick: %+v %+v", mail, sms)
	}
}
