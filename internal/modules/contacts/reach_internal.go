package contacts

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/outletview"
)

// SegmentFilter returns the SQL predicates selecting a segment's member contacts (the segments
// module's rule engine), so a broadcast to a segment reaches exactly its members.
type SegmentFilter func(ctx context.Context, tenantID, segmentID uuid.UUID) ([]predicate.Contact, error)

// WithSegmentFilter lets the reach endpoint narrow to a segment.
func WithSegmentFilter(f SegmentFilter) func(*Handler) {
	return func(h *Handler) { h.segmentFilter = f }
}

// consentRecorded is true when the contact's marketing consent has a recorded source (signup or
// checkout opt-in, a form, a lead form). Contacts from before consent was recorded have none, or
// the "legacy_unverified" tag, and only get marketing when the sender attests they agreed.
func consentRecorded(c *ent.Contact) bool {
	if fromLeadForm(c) {
		return true
	}
	src, _ := c.Metadata["consent_source"].(string)
	src = strings.TrimSpace(src)
	return src != "" && src != "legacy_unverified"
}

// fromLeadForm is true for a contact made from a lead (an ad lead form, a funnel form). The owner
// decided on 13 December 2026 that a lead form counts as marketing consent for broadcasts.
func fromLeadForm(c *ent.Contact) bool {
	src, _ := c.Metadata["consent_source"].(string)
	return c.LeadID != nil || strings.TrimSpace(src) == "meta_lead_form"
}

// reachFilters reads the optional contact_types (customer, prospect, recruit, downline),
// from_leads (only contacts made from a lead) and lead_statuses (new, contacted, qualified,
// converted, lost: contacts whose lead has one of these) filters.
func reachFilters(tenantID uuid.UUID, q map[string][]string) []predicate.Contact {
	get := func(k string) []string {
		var out []string
		for _, v := range q[k] {
			for _, p := range strings.Split(v, ",") {
				if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
					out = append(out, p)
				}
			}
		}
		return out
	}
	var f []predicate.Contact
	if types := get("contact_types"); len(types) > 0 {
		f = append(f, contact.ContactTypeIn(types...))
	}
	// birth_month and birth_day narrow to contacts born on that day: the daily birthday greeting.
	// Both must be valid, or the filter is ignored rather than widening to everyone.
	if len(q["birth_month"]) > 0 || len(q["birth_day"]) > 0 {
		m, _ := strconv.Atoi(strings.TrimSpace(firstOf(q["birth_month"])))
		d, _ := strconv.Atoi(strings.TrimSpace(firstOf(q["birth_day"])))
		if m >= 1 && m <= 12 && d >= 1 && d <= 31 {
			f = append(f, contact.BirthMonth(m), contact.BirthDay(d))
		} else {
			// A malformed birthday filter matches no one.
			f = append(f, predicate.Contact(func(s *sql.Selector) { s.Where(sql.False()) }))
		}
	}
	if len(q["from_leads"]) > 0 && q["from_leads"][0] == "true" {
		f = append(f, contact.LeadIDNotNil())
	}
	if statuses := get("lead_statuses"); len(statuses) > 0 {
		args := make([]any, len(statuses))
		for i, s := range statuses {
			args[i] = s
		}
		f = append(f, predicate.Contact(func(s *sql.Selector) {
			leads := sql.Table("leads")
			s.Where(sql.In(s.C(contact.FieldLeadID),
				sql.Select(leads.C("id")).From(leads).Where(sql.And(sql.EQ(leads.C("tenant_id"), tenantID), sql.In(leads.C("status"), args...)))))
		}))
	}
	return f
}

// Reach pages through a tenant's reachable contacts (an email or a phone) in id order, optionally
// narrowed by extra predicates (a segment). Keyset paging: pass the last id as after.
func (s *Service) Reach(ctx context.Context, tenantID uuid.UUID, filter []predicate.Contact, after *uuid.UUID, limit int) ([]*ent.Contact, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := s.client.Contact.Query().
		Where(
			contact.TenantID(tenantID),
			// NOT(a AND b) is NULL, not true, when a name is NULL, which dropped every contact with no
			// name from broadcasts. Only a contact named exactly Walk-in Customer is left out.
			contact.Not(contact.And(contact.FirstNameNotNil(), contact.LastNameNotNil(),
				contact.FirstNameEqualFold("Walk-in"), contact.LastNameEqualFold("Customer"))),
			contact.Or(
				contact.And(contact.EmailNotNil(), contact.EmailNEQ("")),
				contact.And(contact.PhoneNotNil(), contact.PhoneNEQ("")),
			),
		).
		Where(filter...)
	if after != nil {
		q = q.Where(contact.IDGT(*after))
	}
	return q.Order(ent.Asc(contact.FieldID)).Limit(limit).All(ctx)
}

// ReachInternal handles GET /api/v1/internal/contacts/reach?tenant_id=&segment_id=&contact_types=&from_leads=&lead_statuses=&birth_month=&birth_day=&after=&limit=
// S2S only (X-API-Key). notifications-api pages through a tenant's customers for a broadcast:
// names, email, phone and the marketing consent flags it must honour. Keyset paging by id;
// next is "" on the last page.
func (h *Handler) ReachInternal(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tenantID, err := uuid.Parse(q.Get("tenant_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "tenant_id query parameter required", nil)
		return
	}
	// A broadcast sent from an outlet reaches that outlet's contacts.
	if outlet := strings.TrimSpace(q.Get("outlet_id")); outlet != "" {
		if _, err := uuid.Parse(outlet); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_outlet", "outlet_id must be a uuid", nil)
			return
		}
		r = r.WithContext(outletview.With(r.Context(), outlet, h.service.OutletHoldsUntagged(r.Context(), tenantID, outlet)))
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var after *uuid.UUID
	if a := strings.TrimSpace(q.Get("after")); a != "" {
		id, err := uuid.Parse(a)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_after", "after must be a contact id", nil)
			return
		}
		after = &id
	}
	var filter []predicate.Contact
	if s := strings.TrimSpace(q.Get("segment_id")); s != "" {
		segID, err := uuid.Parse(s)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_segment", "segment_id must be a uuid", nil)
			return
		}
		if h.segmentFilter == nil {
			httpapi.Error(w, http.StatusNotImplemented, "segments_unavailable", "segment filtering is not available", nil)
			return
		}
		filter, err = h.segmentFilter(r.Context(), tenantID, segID)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_segment", err.Error(), nil)
			return
		}
	}

	filter = append(filter, reachFilters(tenantID, q)...)
	rows, err := h.service.Reach(r.Context(), tenantID, filter, after, limit)
	if err != nil && !errors.Is(err, context.Canceled) {
		h.logger.Error("s2s contact reach failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "reach_failed", "failed to list contacts", nil)
		return
	}
	next := ""
	if len(rows) == limit {
		next = rows[len(rows)-1].ID.String()
	}
	var dec *ReachDecoration
	if h.reachDecorator != nil {
		if dec, err = h.reachDecorator(r.Context(), tenantID, q, rows); err != nil {
			h.logger.Error("s2s contact reach: decorator failed", zap.Error(err))
			httpapi.Error(w, http.StatusBadGateway, "reach_failed", "failed to prepare the contacts", nil)
			return
		}
		if dec != nil {
			rows = dec.Keep
		}
	}
	noWhatsApp, err := h.service.refusedWhatsApp(r.Context(), tenantID)
	if err != nil {
		// Never a list that leaves out who said no.
		h.logger.Error("s2s contact reach: WhatsApp answers not read", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "reach_failed", "failed to list contacts", nil)
		return
	}
	defaultOn := MarketingDefaultOn(r.Context(), h.service.client, tenantID)
	out := make([]map[string]any, 0, len(rows))
	for _, c := range rows {
		country, _ := c.Metadata["country"].(string)
		mail, phone := MarketingOf(c, defaultOn)
		row := map[string]any{
			"id":         c.ID,
			"first_name": deref(c.FirstName),
			"last_name":  deref(c.LastName),
			"email":      deref(c.Email),
			"phone":      deref(c.Phone),
			"country":    country,
			// News and offers; "greetings" is who may get a holiday or birthday greeting.
			"subscribed_email": mail.Offers,
			"subscribed_sms":   phone.Offers,
			"greetings":        map[string]bool{"email": mail.Greetings, "phone": phone.Greetings},
			"contact_type":     c.ContactType,
			"consent_recorded": consentRecorded(c),
			// Why each channel is on or off, so a sender tells "turned off" from "never asked".
			"consent_basis": map[string]string{"email": mail.Basis, "phone": phone.Basis},
			// They emptied the WhatsApp box of a form: SMS may still reach them, WhatsApp not.
			"whatsapp_refused": noWhatsApp[nationalSubscriberDigits(deref(c.Phone))],
		}
		if dec != nil {
			for k, v := range dec.Extra[c.ID] {
				row[k] = v
			}
		}
		out = append(out, row)
	}
	resp := map[string]any{"data": out, "next": next}
	if dec != nil {
		for k, v := range dec.Flags {
			resp[k] = v
		}
	}
	if q.Has("birth_month") || q.Has("birth_day") {
		// notifications-api refuses a birthday audience without this, so a MarketFlow that
		// ignored the filter can never send a birthday greeting to every contact.
		resp["birthday_filter"] = true
	}
	httpapi.JSON(w, http.StatusOK, resp)
}

func firstOf(vs []string) string {
	if len(vs) == 0 {
		return ""
	}
	return vs[0]
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
