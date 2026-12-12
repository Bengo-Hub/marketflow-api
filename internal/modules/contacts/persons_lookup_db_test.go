package contacts

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/person"
)

// TestLookups_GoThroughThePerson: after a confirmed change through tenant A, tenant B's copied
// columns still hold the old details. The S2S by-phone and by-email lookups and Create's dedup must
// still find B's contact by the new details, in any phone format, and never create a second one.
func TestLookups_GoThroughThePerson(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	ta, tb := uuid.New(), uuid.New()
	seedTenant(t, client, ta)
	seedTenant(t, client, tb)

	oldPhone, newPhone := "+25475500"+digits4(), "+25476600"+digits4()
	oldEmail, newEmail := "old"+suffix4()+"@example.com", "new"+suffix4()+"@example.com"
	p, err := client.Person.Create().SetPhone(oldPhone).SetPhoneE164(oldPhone).
		SetEmail(oldEmail).SetEmailNormalized(oldEmail).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = client.Contact.Delete().Where(contact.TenantIDIn(ta, tb)).Exec(bg)
		_, _ = client.Person.Delete().Where(person.ID(p.ID)).Exec(bg)
	})
	for _, tid := range []uuid.UUID{ta, tb} {
		if _, err := client.Contact.Create().SetTenantID(tid).SetContactType("customer").
			SetLifecycleStage("customer").SetPhone(oldPhone).SetEmail(oldEmail).
			SetPersonID(p.ID).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	cb, err := client.Contact.Query().Where(contact.TenantID(tb)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The confirmed change: the person moves to the new details; B's copy is untouched.
	if err := client.Person.UpdateOne(p).SetPhone(newPhone).SetPhoneE164(newPhone).
		SetEmail(newEmail).SetEmailNormalized(newEmail).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	local := "0" + newPhone[4:]
	for _, ph := range []string{newPhone, local, newPhone[1:]} {
		got, err := svc.ByPhone(ctx, tb, ph)
		if err != nil || got.ID != cb.ID {
			t.Fatalf("ByPhone(%s) = %v, %v; want tenant B's contact", ph, got, err)
		}
		if got.Phone == nil || *got.Phone != newPhone {
			t.Fatalf("ByPhone(%s) reads %v, want the person's number", ph, got.Phone)
		}
	}
	upper := "NEW" + newEmail[3:]
	got, err := svc.ByEmail(ctx, tb, upper)
	if err != nil || got.ID != cb.ID {
		t.Fatalf("ByEmail(%s) = %v, %v; want tenant B's contact", upper, got, err)
	}

	again, err := svc.Create(ctx, CreateInput{TenantID: tb, Phone: &local, ContactType: "customer"})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != cb.ID {
		t.Fatalf("Create by the new number made contact %s, want the existing %s", again.ID, cb.ID)
	}
	n, err := client.Contact.Query().Where(contact.TenantID(tb)).Count(ctx)
	if err != nil || n != 1 {
		t.Fatalf("tenant B holds %d contacts, want 1", n)
	}

	// The shared matcher (known-customer checks, lead deals, opt-outs, the tenant syncer) and the
	// contact search follow the person as well.
	people, err := PersonContacts(ctx, client, tb, newEmail, nationalSubscriberDigits(local))
	if err != nil || len(people) != 1 || people[0].ID != cb.ID {
		t.Fatalf("PersonContacts by the new details = %v, %v; want tenant B's contact", people, err)
	}
	found, err := client.Contact.Query().Where(contact.TenantID(tb), matchQuery(newEmail[:8])).All(ctx)
	if err != nil || len(found) != 1 || found[0].ID != cb.ID {
		t.Fatalf("search by the new email = %v, %v; want tenant B's contact", found, err)
	}

	// An opt-out by the new number reaches B's contact through the person.
	if err := MarkOptedOut(ctx, client, tb, "phone", nationalSubscriberDigits(newPhone), "2026-12-12T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	marked, err := client.Contact.Get(ctx, cb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := marked.Metadata[OptedOutKey].(map[string]any); out["phone"] == nil {
		t.Fatalf("the opt-out by the new number did not reach tenant B's contact: %v", marked.Metadata)
	}

	// A contact made outside Create (the syncer, event consumers) is linked by LinkPerson.
	tc := uuid.New()
	seedTenant(t, client, tc)
	t.Cleanup(func() { _, _ = client.Contact.Delete().Where(contact.TenantID(tc)).Exec(context.Background()) })
	raw, err := client.Contact.Create().SetTenantID(tc).SetContactType("customer").
		SetLifecycleStage("customer").SetPhone(local).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	svc.LinkPerson(ctx, raw)
	linked, _ := client.Contact.Get(ctx, raw.ID)
	if linked.PersonID == nil || *linked.PersonID != p.ID {
		t.Fatalf("LinkPerson linked %v, want the person %s", linked.PersonID, p.ID)
	}

	// An unknown number still misses.
	if _, err := svc.ByPhone(ctx, tb, "+25477700"+digits4()); err == nil {
		t.Fatal("an unknown number must not be found")
	}
}
