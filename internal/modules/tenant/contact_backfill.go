package tenant

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// A one-off fixup on deploy (owner, 2026-12-02): contacts saved before the normalised dedup
// columns existed, or by a path that skipped them (the syncer's owner and walk-in contacts), get
// them filled, so a booking matches them; and every active tenant's owner gets a linked customer
// contact in the platform CRM. Both steps are idempotent, so a rerun only finds less to do.

const (
	contactBackfillBatch      = 500
	contactBackfillMaxBatches = 400 // at most 200k contacts per run
	ownerFetchTries           = 3
	ownerFetchBase            = 500 * time.Millisecond
	ownerFetchCap             = 5 * time.Second
	contactBackfillClaimKey   = "marketflow:fixup:contact-keys-owner-link:2026-12-02"
)

// ClaimFunc takes a once-only key across replicas (sharedcache.ClaimOnce).
type ClaimFunc func(ctx context.Context, key string, ttl time.Duration) bool

// BackfillContactKeys runs the fixup once fleet-wide (claim nil runs it here).
func (s *Syncer) BackfillContactKeys(ctx context.Context, claim ClaimFunc) {
	if claim != nil && !claim(ctx, contactBackfillClaimKey, 30*24*time.Hour) {
		return
	}
	filled, skipped, err := FillContactKeys(ctx, s.client)
	if err != nil {
		s.logger.Warn("contact keys fixup stopped", zap.Error(err))
	}
	s.logger.Info("contact keys fixup", zap.Int("filled", filled), zap.Int("skipped_taken", skipped))
	linked, failed := s.linkActiveOwners(ctx)
	s.logger.Info("owner contact fixup", zap.Int("linked", linked), zap.Int("failed", failed))
}

// FillContactKeys fills email_normalized and phone_subscriber_digits where they are missing. A key
// another contact of the tenant already holds is left empty (the partial unique indexes allow one
// holder), and that contact counts as skipped. Rows are walked by id in bounded batches.
func FillContactKeys(ctx context.Context, db *ent.Client) (filled, skipped int, err error) {
	after := uuid.Nil
	for batch := 0; batch < contactBackfillMaxBatches; batch++ {
		rows, err := db.Contact.Query().Where(contact.IDGT(after), contact.Or(
			contact.And(contact.EmailNormalizedIsNil(), contact.EmailNotNil(), contact.EmailNEQ("")),
			contact.And(contact.PhoneSubscriberDigitsIsNil(), contact.PhoneNotNil(), contact.PhoneNEQ("")),
		)).Order(ent.Asc(contact.FieldID)).Limit(contactBackfillBatch).All(ctx)
		if err != nil {
			return filled, skipped, err
		}
		for _, c := range rows {
			after = c.ID
			email, phone := "", ""
			if c.Email != nil {
				email = *c.Email
			}
			if c.Phone != nil {
				phone = *c.Phone
			}
			ek, pk := contacts.NormalizedKeys(email, phone)
			u, changed := db.Contact.UpdateOne(c), false
			if c.EmailNormalized == nil && ek != "" {
				if taken, _ := db.Contact.Query().Where(contact.TenantID(c.TenantID), contact.EmailNormalized(ek)).Exist(ctx); taken {
					skipped++
				} else {
					u.SetEmailNormalized(ek)
					changed = true
				}
			}
			if c.PhoneSubscriberDigits == nil && pk != "" {
				if taken, _ := db.Contact.Query().Where(contact.TenantID(c.TenantID), contact.PhoneSubscriberDigits(pk)).Exist(ctx); taken {
					skipped++
				} else {
					u.SetPhoneSubscriberDigits(pk)
					changed = true
				}
			}
			if !changed {
				continue
			}
			if err := u.Exec(ctx); err != nil {
				// A concurrent writer took the key between the check and the update.
				if ent.IsConstraintError(err) {
					skipped++
					continue
				}
				return filled, skipped, err
			}
			filled++
		}
		if len(rows) < contactBackfillBatch {
			break
		}
	}
	return filled, skipped, nil
}

// linkActiveOwners reads each active tenant from auth-api (a few tries with backoff and jitter)
// and upserts its owner's linked platform customer contact.
func (s *Syncer) linkActiveOwners(ctx context.Context) (linked, failed int) {
	if s.platformTenantSlug == "" {
		return 0, 0
	}
	tenants, err := s.client.Tenant.Query().Where(enttenant.StatusEQ("active"), enttenant.SlugNEQ(s.platformTenantSlug)).All(ctx)
	if err != nil {
		s.logger.Warn("owner contact fixup: list tenants", zap.Error(err))
		return 0, 0
	}
	for _, t := range tenants {
		if ctx.Err() != nil {
			return linked, failed
		}
		var remote *authTenant
		for try := 1; try <= ownerFetchTries; try++ {
			if remote, err = s.fetchFromAuth(t.Slug); err == nil || errors.Is(err, ErrUnknownTenant) {
				break
			}
			if try < ownerFetchTries {
				select {
				case <-ctx.Done():
					return linked, failed
				case <-time.After(ownerFetchBackoff(try)):
				}
			}
		}
		if err != nil || remote == nil {
			failed++
			continue
		}
		s.upsertPlatformCustomer(ctx, remote)
		linked++
	}
	return linked, failed
}

// ownerFetchBackoff is the wait after the n-th failed read: ownerFetchBase doubling to
// ownerFetchCap, plus up to 20% jitter.
func ownerFetchBackoff(n int) time.Duration {
	d := ownerFetchBase
	for i := 1; i < n && d < ownerFetchCap; i++ {
		d *= 2
	}
	if d > ownerFetchCap {
		d = ownerFetchCap
	}
	return d + time.Duration(rand.Int64N(int64(d/5)+1))
}
