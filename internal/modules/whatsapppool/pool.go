// Package whatsapppool answers notifications-api about a message on the shared Forever WhatsApp
// number that belongs to no business yet (owner decision of 26 December 2026): which business the
// person picked or typed, else which ones hold them as a contact or lead. It returns public
// business names only, never anything from a business's records.
package whatsapppool

import (
	"context"
	"net/http"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// PickPrefix marks the id of a tapped list row that names a business.
const PickPrefix = "pool:"

// maxMatches is how many businesses are offered (a WhatsApp list holds ten rows).
const maxMatches = 9

// Business is one Forever business the person can pick.
type Business struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Name     string    `json:"name"`
}

// Answer is the chosen business, or the ones to offer.
type Answer struct {
	TenantID *uuid.UUID `json:"tenant_id,omitempty"`
	Matches  []Business `json:"matches"`
}

// Resolve reads the person's pick or typed name or FBO ID; without one it offers the businesses
// that already hold this phone number.
func Resolve(ctx context.Context, db *ent.Client, phone, text, replyID string) (Answer, error) {
	out := Answer{Matches: []Business{}}
	isFLP := tenant.BusinessTypeEqualFold(flp.BusinessType)

	if id, err := uuid.Parse(strings.TrimPrefix(replyID, PickPrefix)); err == nil && strings.HasPrefix(replyID, PickPrefix) {
		ok, err := db.Tenant.Query().Where(tenant.ID(id), isFLP).Exist(ctx)
		if err != nil || !ok {
			return out, err
		}
		out.TenantID = &id
		return out, nil
	}

	// A typed FBO ID (the business's slug) or business name counts when only one business fits.
	typed := strings.TrimSpace(text)
	if id := digits(typed); len(id) >= 9 && len(id) == len(strings.Map(dropSpaceDash, typed)) {
		if t, err := db.Tenant.Query().Where(tenant.Slug(id), isFLP).Only(ctx); err == nil {
			out.TenantID = &t.ID
			return out, nil
		} else if !ent.IsNotFound(err) {
			return out, err
		}
	} else if len([]rune(typed)) >= 4 && len([]rune(typed)) <= 80 {
		ids, err := db.Tenant.Query().Where(tenant.NameEqualFold(typed), isFLP).Limit(2).IDs(ctx)
		if err != nil {
			return out, err
		}
		if len(ids) == 1 {
			out.TenantID = &ids[0]
			return out, nil
		}
	}

	p := digits(phone)
	if len(p) < 9 {
		return out, nil
	}
	p = p[len(p)-9:]
	rows, err := db.Tenant.Query().
		Where(isFLP, tenant.Or(
			tenant.HasContactsWith(contact.PhoneSubscriberDigits(p)),
			tenant.HasLeadsWith(lead.PhoneHasSuffix(p)),
		)).
		Order(ent.Asc(tenant.FieldName)).Limit(maxMatches).All(ctx)
	if err != nil {
		return out, err
	}
	for _, t := range rows {
		out.Matches = append(out.Matches, Business{TenantID: t.ID, Name: t.Name})
	}
	return out, nil
}

// Handler serves POST /api/v1/internal/whatsapp/pool-ask (service key).
func Handler(db *ent.Client, log *zap.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Phone   string `json:"phone"`
			Text    string `json:"text"`
			ReplyID string `json:"reply_id"`
		}
		if err := httpapi.DecodeJSON(r, &req); err != nil || req.Phone == "" {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "phone is required", nil)
			return
		}
		out, err := Resolve(r.Context(), db, req.Phone, req.Text, req.ReplyID)
		if err != nil {
			log.Error("whatsapp pool ask failed", zap.Error(err))
			httpapi.Error(w, http.StatusInternalServerError, "pool_ask_failed", "could not look the business up", nil)
			return
		}
		httpapi.JSON(w, http.StatusOK, out)
	}
}

func digits(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
}

func dropSpaceDash(r rune) rune {
	if r == ' ' || r == '-' {
		return -1
	}
	return r
}
