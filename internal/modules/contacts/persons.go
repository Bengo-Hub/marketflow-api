package contacts

import (
	"context"
	"fmt"
	"strings"
	"time"

	hwcontact "github.com/Bengo-Hub/httpware/contact"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/person"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
)

// One person across tenants (owner, 7 December 2026). A customer who buys from several tenants is
// one Person, stored once, and each tenant's Contact links to it. The rules the owner chose:
//   - Match on the E.164 phone and the normalised email, across the whole platform.
//   - When the phone matches one person and the email another, link by phone and flag the clash
//     on the contact (MetaIdentityConflict) for a merge decision; never merge on our own.
//   - A tenant may fill in a detail the person lacks. Changing an existing email or phone needs
//     the customer's confirmation, so it never happens through a contact create or upsert.
//   - A tenant sees only the shared identity and its own link, never which other tenants link.

// MetaIdentityConflict on a contact records a clash found while linking: the email belongs to a
// different person than the phone. A review lists these.
const MetaIdentityConflict = "identity_conflict"

// defaultPhoneRegion reads a number written without a country code as Kenyan.
const defaultPhoneRegion = "KE"

// personKeys are a contact's identity keys as the persons table holds them.
type personKeys struct {
	email, phone string
}

func keysOf(email, phone *string) personKeys {
	var k personKeys
	if email != nil {
		k.email = normalizeEmail(*email)
	}
	if phone != nil && strings.TrimSpace(*phone) != "" {
		if e164, err := hwcontact.NormalizePhone(*phone, defaultPhoneRegion); err == nil {
			k.phone = e164
		}
	}
	return k
}

// linkResult is the person a new contact links to and any clash found on the way.
type linkResult struct {
	PersonID uuid.UUID
	// ConflictPersonID is the other person the email belongs to, when it differs from the
	// phone's person.
	ConflictPersonID uuid.UUID
}

// resolvePerson finds or creates the person for these details. It runs outside the contact's
// transaction: two tenants creating the same new person at once both try the insert, the loser
// hits the unique index and reads the winner's row.
func (s *Service) resolvePerson(ctx context.Context, in CreateInput) (linkResult, error) {
	k := keysOf(in.Email, in.Phone)
	if k.email == "" && k.phone == "" {
		return linkResult{}, nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		byPhone, err := s.personBy(ctx, person.PhoneE164EQ(k.phone), k.phone != "")
		if err != nil {
			return linkResult{}, err
		}
		byEmail, err := s.personBy(ctx, person.EmailNormalizedEQ(k.email), k.email != "")
		if err != nil {
			return linkResult{}, err
		}
		switch {
		case byPhone != nil && byEmail != nil && byPhone.ID != byEmail.ID:
			s.logger.Warn("contact identity conflict: phone and email belong to different people",
				zap.String("phone_person", byPhone.ID.String()), zap.String("email_person", byEmail.ID.String()))
			return linkResult{PersonID: byPhone.ID, ConflictPersonID: byEmail.ID}, nil
		case byPhone != nil:
			s.fillPerson(ctx, byPhone, in, k)
			return linkResult{PersonID: byPhone.ID}, nil
		case byEmail != nil:
			s.fillPerson(ctx, byEmail, in, k)
			return linkResult{PersonID: byEmail.ID}, nil
		}
		c := s.client.Person.Create().SetNillableFirstName(in.FirstName).SetNillableLastName(in.LastName)
		if k.email != "" {
			c.SetEmail(strings.TrimSpace(*in.Email)).SetEmailNormalized(k.email)
		}
		if k.phone != "" {
			c.SetPhone(strings.TrimSpace(*in.Phone)).SetPhoneE164(k.phone)
		}
		p, err := c.Save(ctx)
		if err == nil {
			return linkResult{PersonID: p.ID}, nil
		}
		if !ent.IsConstraintError(err) {
			return linkResult{}, fmt.Errorf("create person: %w", err)
		}
		// Another request created the same person a moment ago: read it on the next pass.
	}
	return linkResult{}, fmt.Errorf("create person: still racing after 3 attempts")
}

// contactViaPerson finds this tenant's contact through the shared person, then the tenant's
// contact linked to it. The person is chosen as resolvePerson links: when the phone and the email
// belong to different people the phone's person wins and the email's is not used, so a clash is
// never deduplicated onto the email's contact. Otherwise whichever key matches a person. Nil when
// no person matches or the tenant has no contact for that person.
func (s *Service) contactViaPerson(ctx context.Context, tenantID uuid.UUID, email, phone *string) *ent.Contact {
	k := keysOf(email, phone)
	byPhone, err := s.personBy(ctx, person.PhoneE164EQ(k.phone), k.phone != "")
	if err != nil {
		return nil
	}
	byEmail, err := s.personBy(ctx, person.EmailNormalizedEQ(k.email), k.email != "")
	if err != nil {
		return nil
	}
	var p *ent.Person
	switch {
	case byPhone != nil:
		p = byPhone
	case byEmail != nil:
		p = byEmail
	default:
		return nil
	}
	c, err := s.client.Contact.Query().
		Where(contact.TenantID(tenantID), contact.PersonID(p.ID)).
		First(ctx)
	if err != nil {
		return nil
	}
	return c
}

// personBy reads the person matching where, nil when there is none or ok is false (no key given).
func (s *Service) personBy(ctx context.Context, where predicate.Person, ok bool) (*ent.Person, error) {
	if !ok {
		return nil, nil
	}
	p, err := s.client.Person.Query().Where(where).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return p, err
}

// fillPerson adds a detail the person lacks (a name, or an email or phone nobody else holds). An
// existing value is never replaced here: that needs the customer's confirmation.
func (s *Service) fillPerson(ctx context.Context, p *ent.Person, in CreateInput, k personKeys) {
	up := p.Update()
	changed := false
	if p.FirstName == nil && in.FirstName != nil && strings.TrimSpace(*in.FirstName) != "" {
		up.SetFirstName(*in.FirstName)
		changed = true
	}
	if p.LastName == nil && in.LastName != nil && strings.TrimSpace(*in.LastName) != "" {
		up.SetLastName(*in.LastName)
		changed = true
	}
	// A placeholder is no email: a real one takes its place.
	if k.email != "" && !placeholderEmail(k.email) && (p.EmailNormalized == nil || placeholderEmail(*p.EmailNormalized)) {
		up.SetEmail(strings.TrimSpace(*in.Email)).SetEmailNormalized(k.email)
		changed = true
	}
	if p.PhoneE164 == nil && k.phone != "" {
		up.SetPhone(strings.TrimSpace(*in.Phone)).SetPhoneE164(k.phone)
		changed = true
	}
	if !changed {
		return
	}
	if err := up.Exec(ctx); err != nil {
		// Most often the email or phone already belongs to another person: leave the person as
		// it was; the detail stays on this tenant's contact only.
		s.logger.Info("person not filled in", zap.String("person_id", p.ID.String()), zap.Error(err))
	}
}

// dropUnlinkedPerson deletes the person once no tenant's contact links to it, in the caller's
// transaction, so a deleted or erased customer's shared identity does not outlive every link.
func dropUnlinkedPerson(ctx context.Context, tx *ent.Tx, personID *uuid.UUID) error {
	if personID == nil {
		return nil
	}
	left, err := tx.Contact.Query().Where(contact.PersonID(*personID)).Exist(ctx)
	if err != nil || left {
		return err
	}
	_, err = tx.Person.Delete().Where(person.ID(*personID)).Exec(ctx)
	return err
}

// conflictMeta is the flag kept on a contact that linked by phone while its email belongs to
// another person.
func conflictMeta(r linkResult) map[string]any {
	if r.ConflictPersonID == uuid.Nil {
		return nil
	}
	return map[string]any{MetaIdentityConflict: map[string]any{
		"email_person_id": r.ConflictPersonID.String(),
		"found_at":        time.Now().UTC().Format(time.RFC3339),
	}}
}
