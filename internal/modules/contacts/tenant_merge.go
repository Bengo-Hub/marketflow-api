package contacts

import (
	"context"
	"fmt"
	"maps"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/outbox"
)

// Metadata keys a tenant merge stamps on a contact it moves.
const (
	MetaOutletID   = "outlet_id"
	MetaMergedFrom = "merged_from"
)

// TenantMergeMove names the two businesses of a tenant merge for the contacts step.
type TenantMergeMove struct {
	SourceID, TargetID uuid.UUID
	SourceSlug         string
	// OutletID is the outlet the source became in the target; moved contacts are tagged with it.
	OutletID uuid.UUID
}

// TenantMergeContacts is what MoveForTenantMerge did.
type TenantMergeContacts struct {
	Moved  int // re-keyed to the target as they are
	Folded int // the same person as a target contact, folded into it
	// Into maps each folded source contact to the target contact it became.
	Into map[uuid.UUID]uuid.UUID
}

// MoveForTenantMerge moves the source's contacts to the target inside tx. A source contact that is
// the same person as a target contact (the same person link, email or phone, in that order) is
// folded into it like Merge does: the target contact keeps its own values and takes what it lacks,
// the source contact is deleted, and crm.contact.merged is queued once under each tenant so
// treasury and pos repoint their rows whether their own merge step runs before or after this one.
// Every other contact moves to the target with its id, so nothing elsewhere needs repointing, and
// is tagged with the outlet and the source.
func MoveForTenantMerge(ctx context.Context, tx *ent.Tx, mv TenantMergeMove) (TenantMergeContacts, error) {
	out := TenantMergeContacts{Into: map[uuid.UUID]uuid.UUID{}}
	src, err := tx.Contact.Query().Where(contact.TenantID(mv.SourceID)).Order(ent.Asc(contact.FieldCreatedAt)).All(ctx)
	if err != nil {
		return out, fmt.Errorf("list source contacts: %w", err)
	}
	for _, c := range src {
		survivor, err := sameTargetPerson(ctx, tx, mv.TargetID, c)
		if err != nil {
			return out, err
		}
		if survivor == nil {
			if err := tx.Contact.UpdateOne(c).SetTenantID(mv.TargetID).SetMetadata(stamped(c.Metadata, mv)).Exec(ctx); err != nil {
				return out, fmt.Errorf("move contact %s: %w", c.ID, err)
			}
			out.Moved++
			continue
		}
		if err := foldIntoTarget(ctx, tx, mv, survivor, c); err != nil {
			return out, err
		}
		out.Into[c.ID] = survivor.ID
		out.Folded++
	}
	return out, nil
}

// sameTargetPerson is the target contact that is the same person as c, nil when there is none.
func sameTargetPerson(ctx context.Context, tx *ent.Tx, target uuid.UUID, c *ent.Contact) (*ent.Contact, error) {
	// The person link first, then email, then phone.
	var keys []predicate.Contact
	if c.PersonID != nil {
		keys = append(keys, contact.PersonID(*c.PersonID))
	}
	if !blank(c.EmailNormalized) {
		keys = append(keys, contact.EmailNormalized(*c.EmailNormalized))
	}
	if !blank(c.PhoneSubscriberDigits) {
		keys = append(keys, contact.PhoneSubscriberDigits(*c.PhoneSubscriberDigits))
	}
	for _, key := range keys {
		found, err := tx.Contact.Query().Where(contact.TenantID(target), key).First(ctx)
		if err == nil {
			return found, nil
		}
		if !ent.IsNotFound(err) {
			return nil, fmt.Errorf("match contact %s: %w", c.ID, err)
		}
	}
	return nil, nil
}

// foldIntoTarget folds the source contact dup into the target contact survivor.
func foldIntoTarget(ctx context.Context, tx *ent.Tx, mv TenantMergeMove, survivor, dup *ent.Contact) error {
	// The survivor takes an email or phone only when no other target contact holds it: the target
	// keeps one contact per email and per phone.
	carry := *dup
	if taken, err := heldByOther(ctx, tx, mv.TargetID, survivor.ID, contact.EmailNormalized, dup.EmailNormalized); err != nil {
		return err
	} else if taken {
		carry.Email, carry.EmailNormalized = nil, nil
	}
	if taken, err := heldByOther(ctx, tx, mv.TargetID, survivor.ID, contact.PhoneSubscriberDigits, dup.PhoneSubscriberDigits); err != nil {
		return err
	} else if taken {
		carry.Phone, carry.PhoneSubscriberDigits = nil, nil
	}
	// The survivor is the target's own contact: it takes the source's metadata keys it lacks but
	// never the outlet tag, since the person is not one outlet's.
	carry.Metadata = dup.Metadata

	if _, _, err := repointContactRefs(ctx, tx, []uuid.UUID{dup.ID}, survivor.ID); err != nil {
		return err
	}
	if err := tx.Contact.DeleteOne(dup).Exec(ctx); err != nil {
		return fmt.Errorf("delete folded contact %s: %w", dup.ID, err)
	}
	if survivor.PersonID != nil || dup.PersonID == nil {
		if err := dropUnlinkedPerson(ctx, tx, dup.PersonID); err != nil {
			return fmt.Errorf("drop unlinked person: %w", err)
		}
	}
	upd := applyMergedIdentity(tx.Contact.UpdateOneID(survivor.ID), survivor, []*ent.Contact{&carry})
	if survivor.PersonID == nil && dup.PersonID != nil {
		upd.SetPersonID(*dup.PersonID)
	}
	if err := upd.Exec(ctx); err != nil {
		return fmt.Errorf("carry contact %s onto %s: %w", dup.ID, survivor.ID, err)
	}
	for _, tenant := range []uuid.UUID{mv.TargetID, mv.SourceID} {
		ev := contactMergedEvent(survivor.ID, tenant, []uuid.UUID{dup.ID})
		ev.Payload["merged_from_tenant_id"] = mv.SourceID.String()
		if err := outbox.Enqueue(ctx, tx.OutboxEvent, ev); err != nil {
			return err
		}
	}
	return nil
}

// heldByOther reports whether a target contact other than survivor holds value in field.
func heldByOther(ctx context.Context, tx *ent.Tx, target, survivor uuid.UUID, field func(string) predicate.Contact, value *string) (bool, error) {
	if blank(value) {
		return false, nil
	}
	n, err := tx.Contact.Query().Where(contact.TenantID(target), contact.IDNEQ(survivor), field(*value)).Exist(ctx)
	if err != nil {
		return false, fmt.Errorf("check target contacts: %w", err)
	}
	return n, nil
}

// stamped is md with the outlet and the source business a merge moved the contact from.
func stamped(md map[string]any, mv TenantMergeMove) map[string]any {
	out := maps.Clone(md)
	if out == nil {
		out = map[string]any{}
	}
	if mv.OutletID != uuid.Nil {
		out[MetaOutletID] = mv.OutletID.String()
	}
	out[MetaMergedFrom] = mv.SourceSlug
	return out
}
