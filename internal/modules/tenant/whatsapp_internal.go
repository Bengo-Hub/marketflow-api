package tenant

import (
	"net/http"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// maxWhatsAppLookup caps one lookup: notifications-api asks once per page of a platform broadcast
// (at most 500 tenants).
const maxWhatsAppLookup = 500

type whatsAppNumber struct {
	TenantID       string `json:"tenant_id"`
	WhatsAppNumber string `json:"whatsapp_number"`
}

// WhatsAppNumbersInternal handles GET /api/v1/internal/tenants/whatsapp-numbers?tenant_ids=a,b
// S2S only (X-API-Key). The business WhatsApp number each tenant keeps in MarketFlow (its
// profile), for the tenants that have one. notifications-api uses it as the fallback phone of a
// platform broadcast when auth-api has no number for the business: most owners keep their number
// here only, so the Christmas 2026 greeting showed WhatsApp "Not used" for them. One query.
func (h *Handler) WhatsAppNumbersInternal(w http.ResponseWriter, r *http.Request) {
	var ids []uuid.UUID
	for _, s := range strings.Split(r.URL.Query().Get("tenant_ids"), ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		id, err := uuid.Parse(s)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_tenant_id", "tenant_ids must be UUIDs", nil)
			return
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant_ids", "tenant_ids query parameter required", nil)
		return
	}
	if len(ids) > maxWhatsAppLookup {
		httpapi.Error(w, http.StatusBadRequest, "too_many_tenants", "at most 500 tenant_ids per call", nil)
		return
	}
	rows, err := h.db.Tenant.Query().
		Where(enttenant.IDIn(ids...), enttenant.WhatsappNumberNotNil(), enttenant.WhatsappNumberNEQ("")).
		Select(enttenant.FieldID, enttenant.FieldWhatsappNumber).
		All(r.Context())
	if err != nil {
		h.logger.Error("internal whatsapp numbers", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "server_error", "could not load tenants", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": whatsAppNumbers(rows)})
}

func whatsAppNumbers(rows []*ent.Tenant) []whatsAppNumber {
	out := make([]whatsAppNumber, 0, len(rows))
	for _, t := range rows {
		if t.WhatsappNumber == nil || strings.TrimSpace(*t.WhatsappNumber) == "" {
			continue
		}
		out = append(out, whatsAppNumber{TenantID: t.ID.String(), WhatsAppNumber: strings.TrimSpace(*t.WhatsappNumber)})
	}
	return out
}
