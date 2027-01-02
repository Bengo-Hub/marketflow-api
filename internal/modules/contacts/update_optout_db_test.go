package contacts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
)

// A website or another service hands on a guest's "no": PUT with opted_out ends every kind of
// message, and a contact that is gone is a final 404 on both routes, never a 500 to try again.
func TestUpdateTakesANoAndSaysWhenTheContactIsGone(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	tid := uuid.New()
	seedTenant(t, client, tid)
	t.Cleanup(func() { _, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(context.Background()) })
	h := NewHandler(svc, zap.NewNop())
	r := chi.NewRouter()
	r.Put("/contacts/{id}", h.Update)
	r.Put("/internal/contacts/{id}", h.UpdateInternal)
	put := func(path string, id uuid.UUID) int {
		t.Helper()
		body := map[string]any{"opted_out": true}
		if path == "/internal/contacts/" {
			body["tenant_id"] = tid // this route has no tenant header
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, path+id.String(), bytes.NewReader(raw))
		req.Header.Set("X-Tenant-ID", tid.String())
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	for i, path := range []string{"/contacts/", "/internal/contacts/"} {
		c := seedContact(t, client, tid, "+25470000020"+string(rune('1'+i)))
		if code := put(path, c.ID); code != http.StatusOK {
			t.Fatalf("%s: %d", path, code)
		}
		c = client.Contact.GetX(ctx, c.ID)
		if mail, sms := MarketingOf(c, true); mail.Offers || mail.Greetings || sms.Offers || sms.Greetings || c.Metadata[OptedOutKey] == nil {
			t.Errorf("%s: mail %+v, sms %+v, meta %v", path, mail, sms, c.Metadata)
		}
		if code := put(path, uuid.New()); code != http.StatusNotFound {
			t.Errorf("%s of a contact that is gone: %d", path, code)
		}
	}
}
