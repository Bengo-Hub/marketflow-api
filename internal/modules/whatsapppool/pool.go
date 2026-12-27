// Package whatsapppool answers notifications-api about a message on the shared Forever WhatsApp
// number that belongs to no business yet (owner decision of 26 December 2026): which business the
// person picked or named, else which ones hold them as a contact or lead. A business is known by
// its own name and by the people who run it. Only those names are returned, never anything from a
// business's records.
package whatsapppool

import (
	"context"
	"net/http"
	"regexp"
	"slices"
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

// idRe finds an FBO ID, typed with or without spaces and dashes.
var idRe = regexp.MustCompile(`\d[\d -]{7,}\d`)

// maxMatches is how many businesses are offered (a WhatsApp list holds ten rows).
const maxMatches = 9

// Business is one Forever business the person can pick, named as its customers know it.
type Business struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Name     string    `json:"name"`
	// Detail is the business name when Name is the person who runs it.
	Detail string `json:"detail,omitempty"`
}

// Answer is the chosen business, or the ones to offer.
type Answer struct {
	TenantID *uuid.UUID `json:"tenant_id,omitempty"`
	// Name is the chosen business as its customers know it.
	Name    string     `json:"name,omitempty"`
	Matches []Business `json:"matches"`
	// Named is true when Matches fit a name in the message, false when they only know the phone.
	Named bool `json:"named"`
}

func chosen(c candidate) Answer {
	return Answer{TenantID: &c.id, Name: c.shown(), Matches: []Business{}}
}

func offer(list []candidate, named bool) Answer {
	out := Answer{Matches: []Business{}, Named: named}
	for _, c := range list[:min(len(list), maxMatches)] {
		b := Business{TenantID: c.id, Name: c.shown()}
		if c.names[0] != b.Name {
			b.Detail = c.names[0]
		}
		out.Matches = append(out.Matches, b)
	}
	return out
}

// Resolve reads the person's pick, or the name or FBO ID in their message; without one it offers
// the businesses that already hold this phone number.
func Resolve(ctx context.Context, dir *Directory, phone, text, replyID string) (Answer, error) {
	none := Answer{Matches: []Business{}}
	all, err := dir.all(ctx)
	if err != nil {
		return none, err
	}
	if picked, ok := strings.CutPrefix(replyID, PickPrefix); ok {
		for _, c := range all {
			if c.id.String() == picked {
				return chosen(c), nil
			}
		}
	}
	for _, id := range idRe.FindAllString(text, -1) {
		id = digits(id)
		for _, c := range all {
			if len(id) >= 9 && c.slug == id {
				return chosen(c), nil
			}
		}
	}
	sure, maybe := matchNames(text, all)
	if sure != nil {
		return chosen(*sure), nil
	}
	if len(maybe) > 0 {
		return offer(maybe, true), nil
	}

	p := digits(phone)
	if len(p) < 9 {
		return none, nil
	}
	p = p[len(p)-9:]
	ids, err := dir.DB.Tenant.Query().
		Where(tenant.BusinessTypeEqualFold(flp.BusinessType), tenant.Or(
			tenant.HasContactsWith(contact.PhoneSubscriberDigits(p)),
			tenant.HasLeadsWith(lead.PhoneHasSuffix(p)),
		)).
		Order(ent.Asc(tenant.FieldName)).Limit(maxMatches).IDs(ctx)
	if err != nil {
		return none, err
	}
	var known []candidate
	for _, c := range all {
		if slices.Contains(ids, c.id) {
			known = append(known, c)
		}
	}
	return offer(known, false), nil
}

// Handler serves POST /api/v1/internal/whatsapp/pool-ask (service key).
func Handler(dir *Directory, log *zap.Logger) http.HandlerFunc {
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
		out, err := Resolve(r.Context(), dir, req.Phone, req.Text, req.ReplyID)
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
