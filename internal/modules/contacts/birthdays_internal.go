package contacts

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Birthday page sizes: the default and the most one call returns.
const (
	defaultBirthdayPage = 200
	maxBirthdayPage     = 500
)

// notErased leaves out contacts stripped after an erasure request.
func notErased() predicate.Contact {
	return contact.Not(predicate.Contact(func(s *sql.Selector) {
		s.Where(sqljson.HasKey(contact.FieldMetadata, sqljson.Path("erased_at")))
	}))
}

// mayReceiveMarketing keeps contacts subscribed on at least one channel, plus lead-form contacts,
// whose consent reachConsent works out per channel.
func mayReceiveMarketing() predicate.Contact {
	return contact.Or(
		contact.SubscribedEmail(true),
		contact.SubscribedSms(true),
		contact.LeadIDNotNil(),
		predicate.Contact(func(s *sql.Selector) {
			s.Where(sqljson.ValueEQ(contact.FieldMetadata, "meta_lead_form", sqljson.Path("consent_source")))
		}),
	)
}

// Birthdays pages through a tenant's contacts born on month/day in id order (keyset: pass the
// last scanned id as after). Erased contacts and contacts subscribed on no channel are left out.
// It returns the rows to send and the cursor of the next page, "" on the last one. A page may
// hold fewer rows than limit when a lead-form contact opted out of every channel.
func (s *Service) Birthdays(ctx context.Context, tenantID uuid.UUID, month, day int, after *uuid.UUID, limit int) ([]*ent.Contact, string, error) {
	if limit <= 0 {
		limit = defaultBirthdayPage
	}
	if limit > maxBirthdayPage {
		limit = maxBirthdayPage
	}
	q := s.client.Contact.Query().Where(
		contact.TenantID(tenantID),
		contact.BirthMonth(month),
		contact.BirthDay(day),
		notErased(),
		mayReceiveMarketing(),
	)
	if after != nil {
		q = q.Where(contact.IDGT(*after))
	}
	rows, err := q.Order(ent.Asc(contact.FieldID)).Limit(limit).All(ctx)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) == limit {
		next = rows[len(rows)-1].ID.String()
	}
	out := rows[:0]
	for _, c := range rows {
		if e, m := reachConsent(c); e || m {
			out = append(out, c)
		}
	}
	return out, next, nil
}

// BirthdaysInternal handles GET /api/v1/internal/contacts/birthdays?tenant_id=&month=&day=&cursor=&limit=
// S2S only (X-API-Key). notifications-api pages through the contacts whose birthday is on month
// and day for its birthday greetings. limit defaults to 200, at most 500; next is "" on the last
// page. Each row: id, first_name, last_name, phone, email, subscribed_email, subscribed_sms,
// contact_type and birthday {month, day, year?, display}.
func (h *Handler) BirthdaysInternal(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tenantID, err := uuid.Parse(q.Get("tenant_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "tenant_id query parameter required", nil)
		return
	}
	month, merr := strconv.Atoi(q.Get("month"))
	day, derr := strconv.Atoi(q.Get("day"))
	if merr != nil || derr != nil || ValidateBirthday(month, day, nil, time.Now()) != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_date", "month (1 to 12) and a day that exists in it are required", nil)
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	var after *uuid.UUID
	cursor := strings.TrimSpace(q.Get("cursor"))
	if cursor == "" {
		cursor = strings.TrimSpace(q.Get("after"))
	}
	if cursor != "" {
		id, err := uuid.Parse(cursor)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_cursor", "cursor must be a contact id", nil)
			return
		}
		after = &id
	}
	rows, next, err := h.service.Birthdays(r.Context(), tenantID, month, day, after, limit)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			h.logger.Error("s2s birthdays list failed", zap.Error(err))
		}
		httpapi.Error(w, http.StatusInternalServerError, "birthdays_failed", "failed to list birthdays", nil)
		return
	}
	h.service.ReadThrough(r.Context(), rows...)
	out := make([]map[string]any, 0, len(rows))
	for _, c := range rows {
		emailOK, smsOK := reachConsent(c)
		out = append(out, map[string]any{
			"id":               c.ID,
			"first_name":       deref(c.FirstName),
			"last_name":        deref(c.LastName),
			"phone":            deref(c.Phone),
			"email":            deref(c.Email),
			"subscribed_email": emailOK,
			"subscribed_sms":   smsOK,
			"contact_type":     c.ContactType,
			"birthday":         birthdayView(c),
		})
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": out, "next": next})
}
