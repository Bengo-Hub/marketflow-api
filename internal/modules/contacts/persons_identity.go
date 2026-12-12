package contacts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	hwcontact "github.com/Bengo-Hub/httpware/contact"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/person"
	"github.com/bengobox/marketflow-api/internal/outbox"
)

// Persons phase 2 (owner, 11 December 2026):
//   - Reads show the shared person's email and phone; a contact with no person, or one flagged
//     with an identity conflict, shows its own copy. The name stays the tenant's own label.
//   - A tenant changes the shared email or phone only with a code sent to the NEW detail: staff
//     ask the customer for it. Every tenant linked to the person then sees the change.
//   - Identity conflicts are reviewed by the platform owner only, since resolving one crosses
//     tenants.

const (
	identityCodeTTL      = 10 * time.Minute
	identityCodeMaxTries = 3
	identityCodeResend   = 30 * time.Second
)

var (
	// ErrIdentityNotLinked: the contact has no shared person; a plain edit changes its details.
	ErrIdentityNotLinked = errors.New("this contact is not linked to a shared person; edit it directly")
	// ErrIdentityUnchanged: the person already has this detail.
	ErrIdentityUnchanged = errors.New("the customer already has this detail")
	// ErrIdentityTaken: another person holds the new detail; the platform owner reviews it.
	ErrIdentityTaken = errors.New("this detail belongs to another customer")
	// ErrIdentityInvalid: not a usable email or phone, or an unknown field.
	ErrIdentityInvalid = errors.New("enter a valid email address or phone number")
	// ErrIdentityCode: the code is wrong, used or expired.
	ErrIdentityCode = errors.New("the code is wrong or has expired")
	// ErrIdentityWait: a code was sent moments ago.
	ErrIdentityWait = errors.New("a code was just sent; wait a moment before asking again")
	// ErrIdentityUnavailable: no code store or sender is configured.
	ErrIdentityUnavailable = errors.New("confirmation codes are not available right now")
)

// CodeStore keeps at most one pending identity code per key. The code itself is never kept, only
// its hash.
type CodeStore interface {
	Put(ctx context.Context, key, hash string, ttl time.Duration) error
	// Get returns "" when there is no code.
	Get(ctx context.Context, key string) (hash string, err error)
	// Fail counts a wrong try and returns the tries so far.
	Fail(ctx context.Context, key string) (int, error)
	// Take removes the code and reports whether this call removed it (single use).
	Take(ctx context.Context, key string) (bool, error)
	// Allow reports whether a new code may be sent now, and starts the wait when it may.
	Allow(ctx context.Context, key string, wait time.Duration) (bool, error)
}

// IdentityCodes sends and checks the codes that confirm a change to a shared email or phone.
type IdentityCodes struct {
	Store CodeStore
	// SendWhatsApp sends the code to an E.164 number (creative.PlatformWhatsApp.SendOTP).
	SendWhatsApp func(ctx context.Context, to, code, key string) error
	// SendEmail sends the code to an address (creative.PlatformWhatsApp.SendEmailOTP).
	SendEmail func(ctx context.Context, to, code, key string) error
}

// WithIdentityCodes enables code-confirmed changes to a shared person's email and phone.
func (s *Service) WithIdentityCodes(c *IdentityCodes) *Service {
	s.identityCodes = c
	return s
}

// identityValue checks and normalises a new email or phone. It returns the value as given and the
// person-table key (normalised email or E.164 phone).
func identityValue(field, value string) (given, key string, err error) {
	given = strings.TrimSpace(value)
	switch field {
	case "email":
		key = normalizeEmail(given)
		if at := strings.LastIndex(key, "@"); at < 1 || at == len(key)-1 || !strings.Contains(key[at:], ".") {
			return "", "", ErrIdentityInvalid
		}
	case "phone":
		e164, perr := hwcontact.NormalizePhone(given, defaultPhoneRegion)
		if perr != nil || e164 == "" {
			return "", "", ErrIdentityInvalid
		}
		key = e164
	default:
		return "", "", ErrIdentityInvalid
	}
	return given, key, nil
}

func identityCodeKey(contactID uuid.UUID, field string) string {
	return "mf:contact-identity:" + contactID.String() + ":" + field
}

// identityHash binds a code to the contact, the field and the new value, so a code sent for one
// number never confirms another.
func identityHash(code string, contactID uuid.UUID, field, key string) string {
	sum := sha256.Sum256([]byte(code + "|" + contactID.String() + "|" + field + "|" + key))
	return hex.EncodeToString(sum[:])
}

// linkedPerson loads the tenant's contact and the person it links to.
func (s *Service) linkedPerson(ctx context.Context, tenantID, contactID uuid.UUID) (*ent.Contact, *ent.Person, error) {
	c, err := s.Get(ctx, tenantID, contactID)
	if err != nil {
		return nil, nil, err
	}
	if c.PersonID == nil {
		return c, nil, ErrIdentityNotLinked
	}
	p, err := s.client.Person.Get(ctx, *c.PersonID)
	if err != nil {
		return c, nil, fmt.Errorf("load person: %w", err)
	}
	return c, p, nil
}

// checkIdentityFree refuses a detail the person already has or another person holds.
func (s *Service) checkIdentityFree(ctx context.Context, p *ent.Person, field, key string) error {
	var current *string
	where := person.PhoneE164EQ(key)
	if field == "email" {
		current, where = p.EmailNormalized, person.EmailNormalizedEQ(key)
	} else {
		current = p.PhoneE164
	}
	if current != nil && *current == key {
		return ErrIdentityUnchanged
	}
	other, err := s.personBy(ctx, where, true)
	if err != nil {
		return err
	}
	if other != nil && other.ID != p.ID {
		return ErrIdentityTaken
	}
	return nil
}

// StartIdentityChange sends a code to the new email or phone of a linked contact's person.
func (s *Service) StartIdentityChange(ctx context.Context, tenantID, contactID uuid.UUID, field, value string) error {
	codes := s.identityCodes
	if codes == nil || codes.Store == nil {
		return ErrIdentityUnavailable
	}
	given, key, err := identityValue(field, value)
	if err != nil {
		return err
	}
	_, p, err := s.linkedPerson(ctx, tenantID, contactID)
	if err != nil {
		return err
	}
	if err := s.checkIdentityFree(ctx, p, field, key); err != nil {
		return err
	}
	send := codes.SendEmail
	to := given
	if field == "phone" {
		send, to = codes.SendWhatsApp, key
	}
	if send == nil {
		return ErrIdentityUnavailable
	}
	storeKey := identityCodeKey(contactID, field)
	ok, err := codes.Store.Allow(ctx, storeKey+":wait", identityCodeResend)
	if err != nil {
		return fmt.Errorf("identity code: %w", err)
	}
	if !ok {
		return ErrIdentityWait
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return fmt.Errorf("identity code: %w", err)
	}
	code := fmt.Sprintf("%06d", n.Int64())
	if err := codes.Store.Put(ctx, storeKey, identityHash(code, contactID, field, key), identityCodeTTL); err != nil {
		return fmt.Errorf("identity code: %w", err)
	}
	if err := send(ctx, to, code, storeKey+":"+uuid.NewString()); err != nil {
		_, _ = codes.Store.Take(ctx, storeKey)
		return fmt.Errorf("identity code: send: %w", err)
	}
	s.logger.Info("identity change code sent", zap.String("contact_id", contactID.String()), zap.String("field", field))
	return nil
}

// ConfirmIdentityChange checks the code and changes the shared person's email or phone, with this
// tenant's own copy, in one transaction. Then every other tenant's linked copy is brought up to
// date (syncLinkedCopies), so a copy is never stale.
func (s *Service) ConfirmIdentityChange(ctx context.Context, tenantID, contactID uuid.UUID, field, value, code string) (*ent.Contact, error) {
	codes := s.identityCodes
	if codes == nil || codes.Store == nil {
		return nil, ErrIdentityUnavailable
	}
	given, key, err := identityValue(field, value)
	if err != nil {
		return nil, err
	}
	storeKey := identityCodeKey(contactID, field)
	want, err := codes.Store.Get(ctx, storeKey)
	if err != nil {
		return nil, fmt.Errorf("identity code: %w", err)
	}
	got := identityHash(strings.TrimSpace(code), contactID, field, key)
	if want == "" || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		if want != "" {
			if tries, ferr := codes.Store.Fail(ctx, storeKey); ferr == nil && tries >= identityCodeMaxTries {
				_, _ = codes.Store.Take(ctx, storeKey)
			}
		}
		return nil, ErrIdentityCode
	}
	if took, terr := codes.Store.Take(ctx, storeKey); terr != nil || !took {
		return nil, ErrIdentityCode
	}

	c, p, err := s.linkedPerson(ctx, tenantID, contactID)
	if err != nil {
		return nil, err
	}
	if err := s.checkIdentityFree(ctx, p, field, key); err != nil {
		return nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("identity change: %w", err)
	}
	pu := tx.Person.UpdateOneID(p.ID)
	cu := tx.Contact.UpdateOneID(c.ID)
	if field == "email" {
		pu.SetEmail(given).SetEmailNormalized(key)
		cu.SetEmail(given).SetEmailNormalized(key)
	} else {
		pu.SetPhone(given).SetPhoneE164(key)
		cu.SetPhone(given)
		if digits := nationalSubscriberDigits(given); digits != "" {
			cu.SetPhoneSubscriberDigits(digits)
		}
	}
	cu.SetMetadata(mergeContactMeta(c.Metadata, map[string]any{
		"identity_confirmed": map[string]any{"field": field, "at": time.Now().UTC().Format(time.RFC3339)},
	}))
	err = pu.Exec(ctx)
	var updated *ent.Contact
	if err == nil {
		updated, err = cu.Save(ctx)
	}
	if err == nil {
		err = outbox.Enqueue(ctx, tx.OutboxEvent, contactUpdatedEvent(updated, []string{field}))
	}
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil, ErrIdentityTaken
		}
		return nil, fmt.Errorf("identity change: %w", err)
	}
	s.logger.Info("shared identity changed by code", zap.String("contact_id", contactID.String()),
		zap.String("person_id", p.ID.String()), zap.String("field", field))
	s.syncLinkedCopies(ctx, p.ID, c.ID, field, given, key)
	return updated, nil
}

// syncLinkedCopies writes a confirmed change into every other tenant's copy of the person, so the
// copy stays a current cache of the person (owner, 12 December 2026: keep the copies, synced, and
// drop nothing). Each contact is updated with its contact.updated event in its own transaction,
// after the change itself has committed: one tenant's row that cannot take the value (its own
// unique index already holds it on another contact) is logged and skipped, and never undoes the
// customer's confirmed change. A contact flagged with an identity conflict keeps its own copy.
func (s *Service) syncLinkedCopies(ctx context.Context, personID, exceptID uuid.UUID, field, given, key string) {
	others, err := s.client.Contact.Query().
		Where(contact.PersonID(personID), contact.IDNEQ(exceptID)).All(ctx)
	if err != nil {
		s.logger.Warn("identity change: linked copies not read", zap.String("person_id", personID.String()), zap.Error(err))
		return
	}
	for _, o := range others {
		if hasIdentityConflict(o) {
			continue
		}
		if err := s.syncOneCopy(ctx, o, field, given, key); err != nil {
			s.logger.Warn("identity change: a linked copy was not updated",
				zap.String("contact_id", o.ID.String()), zap.String("field", field), zap.Error(err))
		}
	}
}

func (s *Service) syncOneCopy(ctx context.Context, o *ent.Contact, field, given, key string) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	cu := tx.Contact.UpdateOneID(o.ID)
	if field == "email" {
		cu.SetEmail(given).SetEmailNormalized(key)
	} else {
		cu.SetPhone(given)
		if digits := nationalSubscriberDigits(given); digits != "" {
			cu.SetPhoneSubscriberDigits(digits)
		}
	}
	updated, err := cu.Save(ctx)
	if err == nil {
		err = outbox.Enqueue(ctx, tx.OutboxEvent, contactUpdatedEvent(updated, []string{field}))
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ReadThrough shows each linked contact's email and phone as the shared person holds them, in
// place, for a response. A contact flagged with an identity conflict keeps its own copy (its email
// belongs to a different person than its phone). Never call it on a contact that is then saved.
func (s *Service) ReadThrough(ctx context.Context, rows ...*ent.Contact) {
	ids := make([]uuid.UUID, 0, len(rows))
	for _, c := range rows {
		if c != nil && c.PersonID != nil && !hasIdentityConflict(c) {
			ids = append(ids, *c.PersonID)
		}
	}
	if len(ids) == 0 {
		return
	}
	persons, err := s.client.Person.Query().Where(person.IDIn(ids...)).All(ctx)
	if err != nil {
		s.logger.Warn("read through persons failed; showing the contacts' own details", zap.Error(err))
		return
	}
	byID := make(map[uuid.UUID]*ent.Person, len(persons))
	for _, p := range persons {
		byID[p.ID] = p
	}
	for _, c := range rows {
		if c == nil || c.PersonID == nil || hasIdentityConflict(c) {
			continue
		}
		p := byID[*c.PersonID]
		if p == nil {
			continue
		}
		if p.Email != nil && strings.TrimSpace(*p.Email) != "" {
			c.Email = p.Email
		}
		if p.Phone != nil && strings.TrimSpace(*p.Phone) != "" {
			c.Phone = p.Phone
		}
	}
}

func hasIdentityConflict(c *ent.Contact) bool {
	_, ok := c.Metadata[MetaIdentityConflict]
	return ok
}

// IdentityConflict is one flagged contact for the platform owner's review.
type IdentityConflict struct {
	ContactID     uuid.UUID  `json:"contact_id"`
	TenantID      uuid.UUID  `json:"tenant_id"`
	FirstName     *string    `json:"first_name,omitempty"`
	LastName      *string    `json:"last_name,omitempty"`
	Email         *string    `json:"email,omitempty"`
	Phone         *string    `json:"phone,omitempty"`
	PhonePersonID *uuid.UUID `json:"phone_person_id,omitempty"`
	EmailPersonID string     `json:"email_person_id,omitempty"`
	FoundAt       string     `json:"found_at,omitempty"`
}

// ListIdentityConflicts lists contacts flagged with an identity conflict, newest first (platform
// owner only: it crosses tenants).
func (s *Service) ListIdentityConflicts(ctx context.Context, limit, offset int) ([]IdentityConflict, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := s.client.Contact.Query().Where(func(sel *sql.Selector) {
		sel.Where(sqljson.HasKey(contact.FieldMetadata, sqljson.Path(MetaIdentityConflict)))
	})
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count conflicts: %w", err)
	}
	rows, err := q.Order(ent.Desc(contact.FieldUpdatedAt)).Limit(limit).Offset(offset).All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list conflicts: %w", err)
	}
	out := make([]IdentityConflict, 0, len(rows))
	for _, c := range rows {
		ic := IdentityConflict{ContactID: c.ID, TenantID: c.TenantID, FirstName: c.FirstName, LastName: c.LastName,
			Email: c.Email, Phone: c.Phone, PhonePersonID: c.PersonID}
		if m, ok := c.Metadata[MetaIdentityConflict].(map[string]any); ok {
			ic.EmailPersonID, _ = m["email_person_id"].(string)
			ic.FoundAt, _ = m["found_at"].(string)
		}
		out = append(out, ic)
	}
	return out, total, nil
}

// Conflict resolutions the platform owner can choose.
const (
	// ResolveKeepPhone keeps the link by phone and clears the flag.
	ResolveKeepPhone = "keep_phone_person"
	// ResolveUseEmail relinks the contact to the person who holds its email.
	ResolveUseEmail = "use_email_person"
)

// ErrConflictNotFound: the contact is not flagged (already resolved, or never was).
var ErrConflictNotFound = errors.New("this contact has no identity conflict")

// ResolveIdentityConflict applies the platform owner's decision on one flagged contact and records
// who decided, when and why on the contact.
func (s *Service) ResolveIdentityConflict(ctx context.Context, contactID uuid.UUID, action, reason, actor string) (*ent.Contact, error) {
	c, err := s.client.Contact.Get(ctx, contactID)
	if err != nil {
		return nil, fmt.Errorf("load contact: %w", err)
	}
	m, ok := c.Metadata[MetaIdentityConflict].(map[string]any)
	if !ok {
		return nil, ErrConflictNotFound
	}
	meta := make(map[string]any, len(c.Metadata)+1)
	for k, v := range c.Metadata {
		if k != MetaIdentityConflict {
			meta[k] = v
		}
	}
	meta["identity_conflict_resolved"] = map[string]any{
		"action": action, "reason": reason, "by": actor,
		"at": time.Now().UTC().Format(time.RFC3339), "was": m,
	}
	up := s.client.Contact.UpdateOneID(c.ID).SetMetadata(meta)
	switch action {
	case ResolveKeepPhone:
	case ResolveUseEmail:
		id, perr := uuid.Parse(fmt.Sprint(m["email_person_id"]))
		if perr != nil {
			return nil, fmt.Errorf("conflict has no email person: %w", perr)
		}
		up.SetPersonID(id)
	default:
		return nil, ErrIdentityInvalid
	}
	out, err := up.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			// The tenant already has another contact linked to the email's person.
			return nil, ErrIdentityTaken
		}
		return nil, fmt.Errorf("resolve conflict: %w", err)
	}
	s.logger.Info("identity conflict resolved", zap.String("contact_id", c.ID.String()),
		zap.String("action", action), zap.String("by", actor))
	return out, nil
}

// RedisCodeStore is the CodeStore on Redis.
type RedisCodeStore struct{ RDB *redis.Client }

func (s RedisCodeStore) Put(ctx context.Context, key, hash string, ttl time.Duration) error {
	_, err := s.RDB.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, key)
		p.HSet(ctx, key, "hash", hash, "tries", 0)
		p.Expire(ctx, key, ttl)
		return nil
	})
	return err
}

func (s RedisCodeStore) Get(ctx context.Context, key string) (string, error) {
	h, err := s.RDB.HGet(ctx, key, "hash").Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return h, err
}

func (s RedisCodeStore) Fail(ctx context.Context, key string) (int, error) {
	n, err := s.RDB.HIncrBy(ctx, key, "tries", 1).Result()
	return int(n), err
}

func (s RedisCodeStore) Take(ctx context.Context, key string) (bool, error) {
	n, err := s.RDB.Del(ctx, key).Result()
	return n == 1, err
}

func (s RedisCodeStore) Allow(ctx context.Context, key string, wait time.Duration) (bool, error) {
	return s.RDB.SetNX(ctx, key, 1, wait).Result()
}
