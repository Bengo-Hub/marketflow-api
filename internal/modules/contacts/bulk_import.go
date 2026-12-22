package contacts

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// BulkImportRow is one contact to upsert. ExternalRef is the caller's own identifier (e.g. a
// legacy system's contact id) used purely to key the response back to the caller's input row —
// it is never stored. ID, if set, is used as the new contact's primary key (useful for a
// migration that wants a stable, pre-computed id it can also feed to downstream services'
// crm_contact_id columns); when dedup matches an existing contact by phone/email, the existing
// contact's real id wins over whatever ID was requested.
type BulkImportRow struct {
	ExternalRef    string
	ID             *uuid.UUID
	Email          *string
	Phone          *string
	FirstName      *string
	LastName       *string
	ContactType    string
	LifecycleStage string
	Metadata       map[string]any
	// SubscribedEmail true records the person's own email opt-in (a newsletter signup); the
	// caller puts consent_source and consent_at in Metadata. It turns the flag on for an existing
	// contact too, and never turns it off.
	SubscribedEmail bool
	// Birthday is set on a new contact, and on an existing one without a birthday when the
	// import runs with UpdateExisting.
	Birthday *Birthday
	// AltPhone is a second phone number, kept in metadata.alt_phone. It is never a dedup key.
	AltPhone string
	// Invalid, when set, fails the row with this reason (a birthday that did not parse).
	Invalid string
}

// BulkImportOptions changes how BulkImport treats rows.
type BulkImportOptions struct {
	// StopAtLimit is the user's own import: new people past the plan's max_contacts are skipped
	// and the result says how many went in. Without it (a sync or a migration from another
	// service) every row is kept, those past the limit are flagged, and the owner is told once a
	// period.
	StopAtLimit bool
	// UpdateExisting fills the empty fields (birthday, first and last name, email,
	// metadata.alt_phone) of a contact a row matches. A value the contact already has is never
	// replaced. Such a row reports "updated" when something was filled.
	UpdateExisting bool
}

// Row statuses a bulk import reports.
const (
	StatusCreated  = "created"
	StatusExisting = "existing"
	StatusUpdated  = "updated"
	StatusFailed   = "failed"
)

// BulkImportRowResult reports what happened to a single input row.
type BulkImportRowResult struct {
	ExternalRef string    `json:"external_ref"`
	ContactID   uuid.UUID `json:"contact_id"`
	Status      string    `json:"status"` // created | existing | updated | failed | skipped_limit
	Error       string    `json:"error,omitempty"`
}

// BulkImportResult summarises a bulk import call.
type BulkImportResult struct {
	Created  int                   `json:"created"`
	Existing int                   `json:"existing"`
	Updated  int                   `json:"updated"`
	Failed   int                   `json:"failed"`
	Results  []BulkImportRowResult `json:"results"`
	// Skipped rows were new people past the plan's max_contacts in the user's own import; Limit
	// and Message then say so (Message is empty when nothing was skipped).
	Skipped      int    `json:"skipped,omitempty"`
	LimitReached bool   `json:"limit_reached,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	Message      string `json:"message,omitempty"`
}

// StatusSkippedLimit is a row not imported because the plan's contact limit was reached.
const StatusSkippedLimit = "skipped_limit"

// BulkImport upserts a batch of contacts for a tenant, deduplicating by phone then email (same
// rule as Create) so re-running an import is idempotent. Never fails the whole batch for one bad
// row — each row's outcome is reported independently in the result. See BulkImportOptions.
func (s *Service) BulkImport(ctx context.Context, tenantID uuid.UUID, rows []BulkImportRow, opts BulkImportOptions) (*BulkImportResult, error) {
	res := &BulkImportResult{Results: make([]BulkImportRowResult, 0, len(rows))}
	gate := &importGate{limit: -1, stop: opts.StopAtLimit}
	if s.contactLimit != nil {
		gate.limit, gate.used = s.contactLimit.Standing(ctx, tenantID)
	}

	for _, row := range rows {
		var (
			id     uuid.UUID
			status string
			err    error
		)
		if row.Invalid != "" {
			status, err = StatusFailed, errors.New(row.Invalid)
		} else {
			id, status, err = s.upsertOne(ctx, tenantID, row, gate, opts.UpdateExisting)
		}
		if status == StatusSkippedLimit {
			res.Results = append(res.Results, BulkImportRowResult{ExternalRef: row.ExternalRef, Status: status})
			continue
		}
		rr := BulkImportRowResult{ExternalRef: row.ExternalRef, Status: status}
		if err != nil {
			res.Failed++
			rr.Status = "failed"
			rr.Error = err.Error()
			s.logger.Warn("bulk import: row failed",
				zap.String("external_ref", row.ExternalRef), zap.Error(err))
		} else {
			rr.ContactID = id
			switch status {
			case StatusCreated:
				res.Created++
			case StatusExisting:
				res.Existing++
			case StatusUpdated:
				res.Updated++
			}
		}
		res.Results = append(res.Results, rr)
	}
	if gate.skipped > 0 {
		res.Skipped, res.LimitReached, res.Limit = gate.skipped, true, gate.limit
		res.Message = LimitMessage(res.Created, gate.limit, gate.skipped)
	}
	if gate.flagged > 0 && s.contactLimit != nil {
		s.contactLimit.Kept(tenantID, gate.limit)
	}

	return res, nil
}

// upsertOne applies the same normalized phone-then-email dedup rule as Create (findExistingContact
// — format-agnostic, not the raw exact-match this used to do), returning the id of the contact
// that now represents this row (existing or newly created) and which of the two happened.
func (s *Service) upsertOne(ctx context.Context, tenantID uuid.UUID, row BulkImportRow, gate *importGate, updateExisting bool) (uuid.UUID, string, error) {
	row.AltPhone = strings.TrimSpace(row.AltPhone)
	emailNorm := ""
	if row.Email != nil {
		emailNorm = normalizeEmail(*row.Email)
	}
	phoneDigits := ""
	if row.Phone != nil {
		phoneDigits = nationalSubscriberDigits(*row.Phone)
	}
	if existing, _ := s.findExistingContact(ctx, tenantID, row.Email, row.Phone); existing != nil {
		if row.SubscribedEmail && !existing.SubscribedEmail {
			updated, err := s.client.Contact.UpdateOne(existing).SetSubscribedEmail(true).
				SetMetadata(mergeContactMeta(existing.Metadata, row.Metadata)).Save(ctx)
			if err != nil {
				return uuid.Nil, "failed", fmt.Errorf("opt in contact: %w", err)
			}
			existing = updated
		}
		if updateExisting {
			filled, err := s.fillEmpty(ctx, tenantID, existing, row)
			if err != nil {
				return existing.ID, StatusFailed, err
			}
			if filled {
				return existing.ID, StatusUpdated, nil
			}
		}
		return existing.ID, StatusExisting, nil
	}

	switch gate.next() {
	case gateSkip:
		return uuid.Nil, StatusSkippedLimit, nil
	case gateFlag:
		row.Metadata = mergeContactMeta(row.Metadata, map[string]any{MetaOverLimit: "max_contacts"})
	}
	if row.AltPhone != "" {
		row.Metadata = mergeContactMeta(row.Metadata, map[string]any{MetaAltPhone: row.AltPhone})
	}

	contactType := row.ContactType
	if contactType == "" {
		contactType = "customer"
	}

	builder := s.client.Contact.Create().
		SetTenantID(tenantID).
		SetContactType(contactType)
	if row.ID != nil {
		builder = builder.SetID(*row.ID)
	}
	if row.LifecycleStage != "" {
		builder = builder.SetLifecycleStage(row.LifecycleStage)
	}
	builder = builder.
		SetNillableEmail(row.Email).
		SetNillablePhone(row.Phone).
		SetNillableFirstName(row.FirstName).
		SetNillableLastName(row.LastName)
	if emailNorm != "" {
		builder = builder.SetEmailNormalized(emailNorm)
	}
	if phoneDigits != "" {
		builder = builder.SetPhoneSubscriberDigits(phoneDigits)
	}
	if row.Metadata != nil {
		builder = builder.SetMetadata(row.Metadata)
	}
	if row.SubscribedEmail {
		builder = builder.SetSubscribedEmail(true)
	}
	if row.Birthday != nil {
		builder = builder.SetBirthMonth(row.Birthday.Month).SetBirthDay(row.Birthday.Day).
			SetNillableBirthYear(row.Birthday.Year)
	}

	created, err := builder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			// Lost a race against a concurrent import/upsert of the same phone/email — the row IS
			// represented, just by the winner's contact, not a failure to report.
			if existing, ferr := s.findExistingContact(ctx, tenantID, row.Email, row.Phone); ferr == nil && existing != nil {
				return existing.ID, "existing", nil
			}
			// Otherwise it's our own requested id colliding — surface a clear error rather than
			// the raw constraint message.
			return uuid.Nil, "failed", fmt.Errorf("create contact: id or unique field conflict: %w", err)
		}
		return uuid.Nil, "failed", fmt.Errorf("create contact: %w", err)
	}
	return created.ID, "created", nil
}

// MetaAltPhone is the metadata key holding a contact's second phone number.
const MetaAltPhone = "alt_phone"

// fillEmpty gives an existing contact the row's birthday, names, email, phone and alt phone where
// the contact has none, through Update so a filled email or phone links the shared person like any
// edit. A value the contact already has is never replaced. When the row's email or phone already
// belongs to another contact, the other fields are still filled. It reports whether anything changed.
func (s *Service) fillEmpty(ctx context.Context, tenantID uuid.UUID, c *ent.Contact, row BulkImportRow) (bool, error) {
	var in UpdateInput
	n := 0
	if row.Birthday != nil && c.BirthMonth == nil {
		in.Birthday = row.Birthday
		n++
	}
	if blank(c.FirstName) && !blank(row.FirstName) {
		in.FirstName = trimmedOrNil(row.FirstName)
		n++
	}
	if blank(c.LastName) && !blank(row.LastName) {
		in.LastName = trimmedOrNil(row.LastName)
		n++
	}
	if blank(c.Email) && !blank(row.Email) {
		in.Email = trimmedOrNil(row.Email)
		n++
	}
	// A contact matched by email that has no phone takes the row's (website learners and guardians
	// first come in with an email only).
	if blank(c.Phone) && !blank(row.Phone) {
		in.Phone = trimmedOrNil(row.Phone)
		n++
	}
	if row.AltPhone != "" {
		if cur, _ := c.Metadata[MetaAltPhone].(string); strings.TrimSpace(cur) == "" {
			in.Metadata = mergeContactMeta(c.Metadata, map[string]any{MetaAltPhone: row.AltPhone})
			n++
		}
	}
	if n == 0 {
		return false, nil
	}
	_, err := s.Update(ctx, tenantID, c.ID, in)
	if err != nil && (in.Email != nil || in.Phone != nil) && ent.IsConstraintError(err) {
		// The email or phone is another contact's: keep the rest, leave those two as they were.
		if in.Email != nil {
			in.Email = nil
			n--
		}
		if in.Phone != nil {
			in.Phone = nil
			n--
		}
		if n == 0 {
			return false, nil
		}
		_, err = s.Update(ctx, tenantID, c.ID, in)
	}
	if err != nil {
		return false, fmt.Errorf("fill existing contact: %w", err)
	}
	return true, nil
}

// mergeContactMeta adds the patch's keys to a contact's metadata, keeping every other key.
func mergeContactMeta(current, patch map[string]any) map[string]any {
	out := make(map[string]any, len(current)+len(patch))
	for k, v := range current {
		out[k] = v
	}
	for k, v := range patch {
		out[k] = v
	}
	return out
}
