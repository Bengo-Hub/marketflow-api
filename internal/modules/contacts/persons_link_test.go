package contacts

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
)

// The merge links old unlinked contacts by the same rule as a new contact: one person across
// tenants, a same-tenant pair keeps one link and leaves the other for a person to merge, and a
// rerun changes nothing (owner, 10 December 2026). Contacts are read in id order, which is
// random here, so the checks hold whichever row comes first.
func TestLinkUnlinkedPersons(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	for _, tid := range []uuid.UUID{a, b} {
		seedTenant(t, client, tid)
		tid := tid
		t.Cleanup(func() { _, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(context.Background()) })
	}
	tag := uuid.NewString()[:8]
	email := "link." + tag + "@example.com"
	phone := fmt.Sprintf("+25473%07d", rand.IntN(10_000_000))
	add := func(tid uuid.UUID, email, phone *string) *ent.Contact {
		c, err := client.Contact.Create().SetTenantID(tid).SetContactType("customer").
			SetNillableEmail(email).SetNillablePhone(phone).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	atA := add(a, &email, &phone) // the person, at tenant A
	twinA := add(a, nil, &phone)  // the same person again at A, by phone only
	atB := add(b, &email, nil)    // the same person at B, by email
	noKey := add(a, nil, nil)

	if _, err := svc.LinkUnlinkedPersons(ctx); err != nil {
		t.Fatal(err)
	}
	get := func(c *ent.Contact) *ent.Contact {
		got, err := client.Contact.Get(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	gA, gTwin, gB := get(atA), get(twinA), get(atB)
	if gB.PersonID == nil {
		t.Fatal("tenant B's contact must link to a person")
	}
	linkedA := 0
	for _, c := range []*ent.Contact{gA, gTwin} {
		if c.PersonID != nil {
			linkedA++
			if *c.PersonID != *gB.PersonID {
				t.Fatalf("tenant A links to %s, tenant B to %s: want one person", c.PersonID, gB.PersonID)
			}
		}
	}
	if linkedA != 1 {
		t.Fatalf("tenant A has %d links to the person, want exactly 1", linkedA)
	}
	if get(noKey).PersonID != nil {
		t.Fatal("a contact without email or phone must stay unlinked")
	}

	if _, err := svc.LinkUnlinkedPersons(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*ent.Contact{gA, gTwin, gB} {
		again := get(c)
		if (again.PersonID == nil) != (c.PersonID == nil) || (c.PersonID != nil && *again.PersonID != *c.PersonID) {
			t.Fatalf("rerun changed contact %s", c.ID)
		}
	}
}
