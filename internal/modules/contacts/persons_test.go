package contacts

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/person"
)

// One customer at two tenants is one person with two links, never two copies of the identity; a
// tenant asking again gets its own link back; a phone and email that belong to different people
// link by phone and flag the clash (owner, 7 December 2026).
func TestCreateLinksOnePersonAcrossTenants(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	for _, tid := range []uuid.UUID{a, b, c} {
		seedTenant(t, client, tid)
		tid := tid
		t.Cleanup(func() { _, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(context.Background()) })
	}
	phone := "07" + uuid.NewString()[:8]
	for i, r := range []rune(phone[2:]) { // a valid-looking Kenyan mobile: digits only
		if r < '0' || r > '9' {
			phone = phone[:2+i] + "5" + phone[3+i:]
		}
	}
	email := "wanjiru." + uuid.NewString()[:8] + "@example.com"
	t.Cleanup(func() {
		_, _ = client.Person.Delete().Where(person.Or(person.EmailNormalized(email), person.PhoneE164("+254"+phone[1:]))).Exec(context.Background())
	})

	atA, err := svc.Create(ctx, CreateInput{TenantID: a, Phone: strPtr(phone), FirstName: strPtr("Wanjiru"), ContactType: "customer"})
	if err != nil || atA.PersonID == nil {
		t.Fatalf("tenant A: %v %+v", err, atA)
	}
	// Tenant B knows the same person by the +254 form and adds the email.
	atB, err := svc.Create(ctx, CreateInput{TenantID: b, Phone: strPtr("+254 " + phone[1:]), Email: strPtr(email), ContactType: "customer"})
	if err != nil || atB.PersonID == nil || *atB.PersonID != *atA.PersonID || atB.ID == atA.ID {
		t.Fatalf("tenant B must link the same person with its own contact: %v A=%v B=%v", err, atA.PersonID, atB.PersonID)
	}
	p, _ := client.Person.Get(ctx, *atA.PersonID)
	if p.EmailNormalized == nil || *p.EmailNormalized != email || p.FirstName == nil || *p.FirstName != "Wanjiru" {
		t.Fatalf("the person should hold the name from A and the email B filled in: %+v", p)
	}
	if n, _ := client.Person.Query().Where(person.Or(person.EmailNormalized(email), person.PhoneE164("+254"+phone[1:]))).Count(ctx); n != 1 {
		t.Fatalf("%d persons for one customer", n)
	}
	// Tenant B asking again by email alone gets its own contact.
	again, err := svc.Create(ctx, CreateInput{TenantID: b, Email: strPtr(email), ContactType: "customer"})
	if err != nil || again.ID != atB.ID {
		t.Fatalf("repeat at B: %v %v", err, again)
	}

	// A clash: the email belongs to this person, the phone to a new one.
	otherPhone := "0799" + phone[4:]
	t.Cleanup(func() {
		_, _ = client.Person.Delete().Where(person.PhoneE164("+254" + otherPhone[1:])).Exec(context.Background())
	})
	if _, err := svc.Create(ctx, CreateInput{TenantID: c, Phone: strPtr(otherPhone), ContactType: "customer"}); err != nil {
		t.Fatal(err)
	}
	clash, err := svc.Create(ctx, CreateInput{TenantID: a, Phone: strPtr(otherPhone), Email: strPtr(email), ContactType: "customer"})
	if err != nil {
		t.Fatal(err)
	}
	byPhone, _ := client.Person.Query().Where(person.PhoneE164("+254" + otherPhone[1:])).Only(ctx)
	if clash.PersonID == nil || *clash.PersonID != byPhone.ID {
		t.Fatalf("the clash must link by phone: %v", clash.PersonID)
	}
	flag, _ := clash.Metadata[MetaIdentityConflict].(map[string]any)
	if flag["email_person_id"] != atA.PersonID.String() {
		t.Fatalf("the clash must be flagged with the email's person: %v", clash.Metadata)
	}

	// Each tenant keeps its own label for the person.
	if _, err := svc.Update(ctx, b, atB.ID, UpdateInput{FirstName: strPtr("Mama Wanjiku")}); err != nil {
		t.Fatal(err)
	}
	if p, _ := client.Person.Get(ctx, *atA.PersonID); *p.FirstName != "Wanjiru" {
		t.Fatalf("a tenant's label must not rename the shared person: %v", *p.FirstName)
	}

	// Deleting at A removes A's link only; B still has the person. The last link takes it away.
	if err := svc.Delete(ctx, a, atA.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := client.Person.Query().Where(person.ID(*atA.PersonID)).Exist(ctx); !ok {
		t.Fatal("deleting at one tenant must keep the person for the others")
	}
	if c, err := client.Contact.Get(ctx, atB.ID); err != nil || c.PersonID == nil || *c.PersonID != *atA.PersonID {
		t.Fatalf("tenant B's link must stay: %v %v", err, c)
	}
	if err := svc.Delete(ctx, b, atB.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := client.Person.Query().Where(person.ID(*atA.PersonID)).Exist(ctx); ok {
		t.Fatal("a person no tenant links to must go")
	}
}
