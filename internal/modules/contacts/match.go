package contacts

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// Contact metadata keys that link a platform CRM contact to the tenant it owns.
const (
	MetaLinkedTenantID   = "linked_tenant_id"
	MetaLinkedTenantSlug = "linked_tenant_slug"
	MetaPlatformRole     = "platform_role"
	RoleTenantOwner      = "tenant_owner"
	// MetaExistingCustomer marks a meeting or lead booked by someone the CRM already knows as a
	// customer.
	MetaExistingCustomer = "existing_customer"
)

// Match is the CRM contact a booking's email or phone belongs to.
type Match struct {
	ContactID        uuid.UUID
	LinkedTenantSlug string
	// IsCustomer is true for a customer contact: contact_type customer, lifecycle customer or
	// evangelist, or a contact linked to a tenant it owns.
	IsCustomer bool
}

// Found reports whether a contact matched at all.
func (m Match) Found() bool { return m.ContactID != uuid.Nil }

// Metadata is what a meeting or lead of a known customer carries; nil when m is not one.
func (m Match) Metadata() map[string]any {
	if !m.IsCustomer {
		return nil
	}
	md := map[string]any{MetaExistingCustomer: true, "contact_id": m.ContactID.String()}
	if m.LinkedTenantSlug != "" {
		md[MetaLinkedTenantSlug] = m.LinkedTenantSlug
	}
	return md
}

// IsCustomerContact reports whether the contact is a customer (see Match.IsCustomer).
func IsCustomerContact(c *ent.Contact) bool {
	if c == nil {
		return false
	}
	if c.ContactType == "customer" || c.LifecycleStage == "customer" || c.LifecycleStage == "evangelist" {
		return true
	}
	id, _ := c.Metadata[MetaLinkedTenantID].(string)
	return id != ""
}

// MatchKnown finds the tenant's contact with this email (any case) or phone (last nine digits).
// Among several, a customer wins over a lead-stage contact and a tenant-linked one over the rest;
// the oldest wins a tie. A zero Match means nobody matched.
func MatchKnown(ctx context.Context, db *ent.Client, tenantID uuid.UUID, email, phone string) (Match, error) {
	people, err := PersonContacts(ctx, db, tenantID, email, nationalSubscriberDigits(phone))
	if err != nil || len(people) == 0 {
		return Match{}, err
	}
	best, rank := people[0], -1
	for _, c := range people {
		r := 0
		if IsCustomerContact(c) {
			r = 1
		}
		if s, _ := c.Metadata[MetaLinkedTenantSlug].(string); s != "" {
			r = 2
		}
		if r > rank {
			best, rank = c, r
		}
	}
	slug, _ := best.Metadata[MetaLinkedTenantSlug].(string)
	return Match{ContactID: best.ID, LinkedTenantSlug: slug, IsCustomer: IsCustomerContact(best)}, nil
}

// NormalizedKeys are the dedup columns for an email and phone: the lower-case trimmed email and
// the phone's last nine digits ("" when either is missing or too short).
func NormalizedKeys(email, phone string) (string, string) {
	d := nationalSubscriberDigits(phone)
	if len(d) != 9 {
		d = ""
	}
	return normalizeEmail(email), d
}
