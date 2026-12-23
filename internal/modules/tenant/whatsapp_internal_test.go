package tenant

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestWhatsAppNumbersInternalRejectsBadInput(t *testing.T) {
	h := NewHandler(nil, zap.NewNop())
	many := make([]string, maxWhatsAppLookup+1)
	for i := range many {
		many[i] = uuid.NewString()
	}
	for name, q := range map[string]string{
		"missing":  "",
		"not uuid": "?tenant_ids=abc",
		"too many": "?tenant_ids=" + strings.Join(many, ","),
	} {
		rec := httptest.NewRecorder()
		h.WhatsAppNumbersInternal(rec, httptest.NewRequest(http.MethodGet, "/internal/tenants/whatsapp-numbers"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, rec.Code)
		}
	}
}

func TestWhatsAppNumbersSkipsBlank(t *testing.T) {
	num, blank := " +254711000250 ", "  "
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	got := whatsAppNumbers([]*ent.Tenant{{ID: a, WhatsappNumber: &num}, {ID: b, WhatsappNumber: &blank}, {ID: c}})
	if len(got) != 1 || got[0].TenantID != a.String() || got[0].WhatsAppNumber != "+254711000250" {
		t.Fatalf("got %+v", got)
	}
}
