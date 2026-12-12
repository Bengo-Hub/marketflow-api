package contacts

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// The merge of existing duplicates into persons (owner, 10 December 2026, after the dry run of
// 577 contacts: "build it, run on prod"). Each contact that has an email or phone but no person
// goes through resolvePerson, the same rule a new contact follows: the phone wins, a clash is
// flagged on the contact (MetaIdentityConflict) and never merged on our own, and a person only
// gains details it lacks. No contact is deleted or changed beyond its person link and that flag,
// and no event is sent: nothing about the customer changed for the tenant.

// PersonsLinkResult counts what one run did.
type PersonsLinkResult struct {
	Scanned   int `json:"scanned"`   // unlinked contacts read
	NoKey     int `json:"no_key"`    // no usable email or phone: left unlinked
	Linked    int `json:"linked"`    // now link to a person
	Conflicts int `json:"conflicts"` // linked by phone, email flagged as another person's
	// SameTenant are contacts whose person another contact of the same tenant already links to.
	// They stay unlinked for a person to merge with the contact merge tool.
	SameTenant int `json:"same_tenant"`
	Failed     int `json:"failed"`
}

// LinkUnlinkedPersons links every keyed contact without a person. It is safe to run again: a
// linked contact is not read twice, and each person is found before one is made.
//
// Contacts with both an email and a phone go first, so each person starts with both keys: a
// phone-only row read first would make a person without the email, and an email-only row of the
// same customer would then make a second one.
func (s *Service) LinkUnlinkedPersons(ctx context.Context) (PersonsLinkResult, error) {
	var res PersonsLinkResult
	both := []predicate.Contact{contact.EmailNotNil(), contact.EmailNEQ(""), contact.PhoneNotNil(), contact.PhoneNEQ("")}
	if err := s.linkPass(ctx, both, &res); err != nil {
		return res, err
	}
	return res, s.linkPass(ctx, nil, &res)
}

// linkPass links the unlinked contacts matching where, in id pages of 500.
func (s *Service) linkPass(ctx context.Context, where []predicate.Contact, res *PersonsLinkResult) error {
	var after uuid.UUID
	for {
		q := s.client.Contact.Query().Where(contact.PersonIDIsNil()).Where(where...).Order(ent.Asc(contact.FieldID)).Limit(500)
		if after != uuid.Nil {
			q = q.Where(contact.IDGT(after))
		}
		page, err := q.All(ctx)
		if err != nil {
			return err
		}
		for _, c := range page {
			after = c.ID
			// The second pass reads only rows still unlinked; one the first pass left (a
			// same-tenant twin, a failure) is counted again there, so count it once.
			if where == nil && s.seenInFirstPass(c) {
				continue
			}
			res.Scanned++
			s.linkOne(ctx, c, res)
		}
		if len(page) < 500 {
			return nil
		}
	}
}

// seenInFirstPass reports whether the both-keys pass already read this contact.
func (s *Service) seenInFirstPass(c *ent.Contact) bool {
	return c.Email != nil && *c.Email != "" && c.Phone != nil && *c.Phone != ""
}

// LinkPerson links a contact made outside Create (the tenant syncer, event consumers) to its
// person, by the same rules as Create: find or create the person by E.164 phone and normalised
// email, flag a clash, and never give one tenant two contacts for the same person. An already
// linked contact, or one with no email or phone, is left alone. Failures are logged, not
// returned: the contact stands without its link and the platform owner's link-unlinked run
// picks it up later.
func (s *Service) LinkPerson(ctx context.Context, c *ent.Contact) {
	if c == nil || c.PersonID != nil {
		return
	}
	var res PersonsLinkResult
	s.linkOne(ctx, c, &res)
}

func (s *Service) linkOne(ctx context.Context, c *ent.Contact, res *PersonsLinkResult) {
	k := keysOf(c.Email, c.Phone)
	if k.email == "" && k.phone == "" {
		res.NoKey++
		return
	}
	link, err := s.resolvePerson(ctx, CreateInput{TenantID: c.TenantID, Email: c.Email, Phone: c.Phone, FirstName: c.FirstName, LastName: c.LastName})
	if err != nil || link.PersonID == uuid.Nil {
		res.Failed++
		s.logger.Warn("person link failed", zap.String("contact_id", c.ID.String()), zap.Error(err))
		return
	}
	taken, err := s.client.Contact.Query().
		Where(contact.TenantID(c.TenantID), contact.PersonID(link.PersonID), contact.IDNEQ(c.ID)).Exist(ctx)
	if err != nil {
		res.Failed++
		return
	}
	if taken {
		res.SameTenant++
		return
	}
	up := s.client.Contact.UpdateOneID(c.ID).SetPersonID(link.PersonID)
	if cm := conflictMeta(link); cm != nil {
		up.SetMetadata(mergeContactMeta(c.Metadata, cm))
	}
	if err := up.Exec(ctx); err != nil {
		if ent.IsConstraintError(err) {
			res.SameTenant++
			return
		}
		res.Failed++
		s.logger.Warn("person link not saved", zap.String("contact_id", c.ID.String()), zap.Error(err))
		return
	}
	res.Linked++
	if link.ConflictPersonID != uuid.Nil {
		res.Conflicts++
	}
}

// PersonsLink handles POST /api/v1/admin/persons/link-unlinked (platform owner only).
func (h *Handler) PersonsLink(w http.ResponseWriter, r *http.Request) {
	res, err := h.service.LinkUnlinkedPersons(r.Context())
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "link_failed", "could not link contacts", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, res)
}
