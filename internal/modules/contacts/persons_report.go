package contacts

import (
	"context"
	"net/http"
	"sort"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// The dry run before existing duplicates are merged into persons (owner, 7 December 2026: report
// first, then ask again). It reads every contact, groups those sharing a normalised email or
// E.164 phone, and counts what a merge would do. Read-only, and it returns ids and counts only:
// no name, email or phone leaves this report.

// PersonsReport is the dry-run answer.
type PersonsReport struct {
	Contacts int `json:"contacts"`
	Linked   int `json:"linked"`   // already have a person_id
	NoKey    int `json:"no_key"`   // no usable email or phone: stay unlinked
	// Persons is how many persons the merge would end with for the unlinked contacts that
	// have a key (one per group).
	Persons int `json:"persons"`
	// CrossTenantGroups are groups spanning more than one tenant: the duplicates the owner asked
	// to stop. CrossTenantContacts counts their contacts.
	CrossTenantGroups   int `json:"cross_tenant_groups"`
	CrossTenantContacts int `json:"cross_tenant_contacts"`
	// SameTenantGroups have two contacts of one tenant in a group (different email and phone
	// rows that a third contact ties together); they need a person to choose which stays.
	SameTenantGroups int `json:"same_tenant_groups"`
	// ConflictGroups hold more than one distinct email or more than one distinct phone: the
	// phone-wins rule decides, and each is listed for review.
	ConflictGroups int `json:"conflict_groups"`
	// ConflictSamples are up to 25 groups to review, as contact ids per tenant.
	ConflictSamples []ConflictSample `json:"conflict_samples"`
}

// ConflictSample is one group to review.
type ConflictSample struct {
	ContactIDs []uuid.UUID `json:"contact_ids"`
	Tenants    int         `json:"tenants"`
	Emails     int         `json:"distinct_emails"`
	Phones     int         `json:"distinct_phones"`
}

type reportRow struct {
	id, tenant   uuid.UUID
	email, phone string
}

// BuildPersonsReport reads contacts in keyset pages of 2,000 and groups them with a union-find
// on their keys. Memory holds ids and keys only.
func (s *Service) BuildPersonsReport(ctx context.Context) (PersonsReport, error) {
	var rep PersonsReport
	var rows []reportRow
	var after uuid.UUID
	for {
		q := s.client.Contact.Query().Order(ent.Asc(contact.FieldID)).Limit(2000)
		if after != uuid.Nil {
			q = q.Where(contact.IDGT(after))
		}
		page, err := q.Select(contact.FieldID, contact.FieldTenantID, contact.FieldEmail, contact.FieldPhone, contact.FieldPersonID).All(ctx)
		if err != nil {
			return rep, err
		}
		for _, c := range page {
			after = c.ID
			rep.Contacts++
			if c.PersonID != nil {
				rep.Linked++
				continue
			}
			k := keysOf(c.Email, c.Phone)
			if k.email == "" && k.phone == "" {
				rep.NoKey++
				continue
			}
			rows = append(rows, reportRow{id: c.ID, tenant: c.TenantID, email: k.email, phone: k.phone})
		}
		if len(page) < 2000 {
			break
		}
	}

	parent := make([]int, len(rows))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	union := func(a, b int) {
		if ra, rb := find(a), find(b); ra != rb {
			parent[ra] = rb
		}
	}
	byEmail, byPhone := map[string]int{}, map[string]int{}
	for i, r := range rows {
		if r.email != "" {
			if j, ok := byEmail[r.email]; ok {
				union(i, j)
			} else {
				byEmail[r.email] = i
			}
		}
		if r.phone != "" {
			if j, ok := byPhone[r.phone]; ok {
				union(i, j)
			} else {
				byPhone[r.phone] = i
			}
		}
	}

	groups := map[int][]int{}
	for i := range rows {
		root := find(i)
		groups[root] = append(groups[root], i)
	}
	rep.Persons = len(groups)
	roots := make([]int, 0, len(groups))
	for r := range groups {
		roots = append(roots, r)
	}
	sort.Ints(roots) // a stable sample order between runs
	for _, root := range roots {
		members := groups[root]
		tenants := map[uuid.UUID]int{}
		emails, phones := map[string]bool{}, map[string]bool{}
		for _, i := range members {
			tenants[rows[i].tenant]++
			if rows[i].email != "" {
				emails[rows[i].email] = true
			}
			if rows[i].phone != "" {
				phones[rows[i].phone] = true
			}
		}
		if len(tenants) > 1 {
			rep.CrossTenantGroups++
			rep.CrossTenantContacts += len(members)
		}
		for _, n := range tenants {
			if n > 1 {
				rep.SameTenantGroups++
				break
			}
		}
		if len(emails) > 1 || len(phones) > 1 {
			rep.ConflictGroups++
			if len(rep.ConflictSamples) < 25 {
				ids := make([]uuid.UUID, 0, len(members))
				for _, i := range members {
					ids = append(ids, rows[i].id)
				}
				rep.ConflictSamples = append(rep.ConflictSamples, ConflictSample{ContactIDs: ids, Tenants: len(tenants), Emails: len(emails), Phones: len(phones)})
			}
		}
	}
	if rep.ConflictSamples == nil {
		rep.ConflictSamples = []ConflictSample{}
	}
	return rep, nil
}

// PersonsReport handles GET /api/v1/admin/persons/duplicates-report (platform owner only).
func (h *Handler) PersonsReport(w http.ResponseWriter, r *http.Request) {
	rep, err := h.service.BuildPersonsReport(r.Context())
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "report_failed", "could not build the report", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, rep)
}
