package contacts

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
)

// The dry run counts cross-tenant duplicates and clashes among unlinked contacts and leaves out
// linked ones (7 December 2026). It writes nothing.
func TestPersonsReportCountsWithoutWriting(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	for _, tid := range []uuid.UUID{a, b} {
		seedTenant(t, client, tid)
		tid := tid
		t.Cleanup(func() { _, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(context.Background()) })
	}
	before, err := svc.BuildPersonsReport(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tag := uuid.NewString()[:8]
	email := "same." + tag + "@example.com"
	// Old-style unlinked rows, as contacts were before persons: inserted directly.
	add := func(tid uuid.UUID, email, phone *string) {
		c := client.Contact.Create().SetTenantID(tid).SetContactType("customer").SetNillableEmail(email).SetNillablePhone(phone)
		if err := c.Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	n := rand.IntN(10_000_000)
	p1, p2 := fmt.Sprintf("+25471%07d", n), fmt.Sprintf("+25472%07d", n)
	add(a, &email, &p1) // tenant A
	add(b, &email, nil) // the same person at B, by email: cross-tenant
	add(b, nil, &p2)    // another person at B
	add(a, nil, &p2)    // and at A by phone: cross-tenant
	add(a, &email, &p2) // ties both: one group with one email and two phones, a clash
	add(a, nil, nil)    // no key

	personsBefore, _ := client.Person.Query().Count(ctx)
	after, err := svc.BuildPersonsReport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d := after.Contacts - before.Contacts; d != 6 {
		t.Fatalf("contacts +%d, want +6", d)
	}
	if d := after.NoKey - before.NoKey; d != 1 {
		t.Fatalf("no key +%d, want +1", d)
	}
	if d := after.CrossTenantGroups - before.CrossTenantGroups; d != 1 {
		t.Fatalf("one tied group spanning both tenants, got +%d", d)
	}
	if d := after.ConflictGroups - before.ConflictGroups; d != 1 {
		t.Fatalf("the tied group has two phones: a clash, got +%d", d)
	}
	if d := after.SameTenantGroups - before.SameTenantGroups; d != 1 {
		t.Fatalf("tenant A holds three contacts of the tied group, got +%d", d)
	}
	if personsAfter, _ := client.Person.Query().Count(ctx); personsAfter != personsBefore {
		t.Fatal("the report must not write")
	}
}
