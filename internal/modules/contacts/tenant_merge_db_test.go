package contacts

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/ent/person"
)

// TestMoveForTenantMerge: The Nook's three guests reach Urban Loft. One is an Urban Loft customer
// by email, one the same person by the person link, and one is new. The two matches fold into
// Urban Loft's own contacts without taking a phone another of its contacts holds; the new guest
// moves with its id and the outlet tag; crm.contact.merged is queued under both businesses for
// each fold.
func TestMoveForTenantMerge(t *testing.T) {
	_, client := newContactsTestService(t)
	ctx := context.Background()
	nook, loft, outlet := uuid.New(), uuid.New(), uuid.New()
	seedTenant(t, client, nook)
	seedTenant(t, client, loft)
	p, err := client.Person.Create().SetFirstName("Wanjiru").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = client.OutboxEvent.Delete().Where(outboxevent.TenantIDIn(nook, loft)).Exec(bg)
		_, _ = client.Contact.Delete().Where(contact.TenantIDIn(nook, loft)).Exec(bg)
		_, _ = client.Person.Delete().Where(person.ID(p.ID)).Exec(bg)
	})
	mk := func(tenant uuid.UUID, set func(*ent.ContactCreate) *ent.ContactCreate) *ent.Contact {
		t.Helper()
		c, err := set(client.Contact.Create().SetTenantID(tenant).SetContactType("customer").SetLifecycleStage("customer")).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	ama := mk(loft, func(c *ent.ContactCreate) *ent.ContactCreate {
		return c.SetEmail("ama@guest.test").SetEmailNormalized("ama@guest.test").SetTotalOrders(2)
	})
	mk(loft, func(c *ent.ContactCreate) *ent.ContactCreate {
		return c.SetPhone("+254712000002").SetPhoneSubscriberDigits("712000002")
	})
	wanjiru := mk(loft, func(c *ent.ContactCreate) *ent.ContactCreate { return c.SetPersonID(p.ID) })

	nookAma := mk(nook, func(c *ent.ContactCreate) *ent.ContactCreate {
		return c.SetEmail("Ama@Guest.test").SetEmailNormalized("ama@guest.test").SetFirstName("Ama").
			SetPhone("+254712000002").SetPhoneSubscriberDigits("712000002").SetTotalOrders(1)
	})
	nookWanjiru := mk(nook, func(c *ent.ContactCreate) *ent.ContactCreate {
		return c.SetPersonID(p.ID).SetPhone("+254712000003").SetPhoneSubscriberDigits("712000003")
	})
	newGuest := mk(nook, func(c *ent.ContactCreate) *ent.ContactCreate {
		return c.SetPhone("+254712000004").SetPhoneSubscriberDigits("712000004").SetMetadata(map[string]any{"source": "the_nook"})
	})

	tx, err := client.Tx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := MoveForTenantMerge(ctx, tx, TenantMergeMove{SourceID: nook, TargetID: loft, SourceSlug: "the-nook", OutletID: outlet})
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if got.Moved != 1 || got.Folded != 2 || got.Into[nookAma.ID] != ama.ID || got.Into[nookWanjiru.ID] != wanjiru.ID {
		t.Fatalf("result %+v", got)
	}
	if n, _ := client.Contact.Query().Where(contact.TenantID(nook)).Count(ctx); n != 0 {
		t.Fatalf("%d contacts left on The Nook", n)
	}
	a, _ := client.Contact.Get(ctx, ama.ID)
	if a.Phone != nil || a.TotalOrders != 3 || a.FirstName == nil || *a.FirstName != "Ama" {
		t.Errorf("Ama: phone %v (another contact holds it), orders %d, name %v", a.Phone, a.TotalOrders, a.FirstName)
	}
	if _, tagged := a.Metadata[MetaOutletID]; tagged {
		t.Error("Urban Loft's own contact took The Nook's outlet tag")
	}
	w, _ := client.Contact.Get(ctx, wanjiru.ID)
	if w.Phone == nil || *w.Phone != "+254712000003" {
		t.Errorf("Wanjiru did not take her phone: %v", w.Phone)
	}
	g, err := client.Contact.Get(ctx, newGuest.ID)
	if err != nil || g.TenantID != loft || g.Metadata[MetaOutletID] != outlet.String() || g.Metadata[MetaMergedFrom] != "the-nook" || g.Metadata["source"] != "the_nook" {
		t.Fatalf("new guest %+v %v", g, err)
	}
	for _, tenant := range []uuid.UUID{nook, loft} {
		n, _ := client.OutboxEvent.Query().Where(outboxevent.TenantID(tenant), outboxevent.AggregateType("crm"), outboxevent.EventType("contact.merged")).Count(ctx)
		if n != 2 {
			t.Errorf("tenant %s: %d crm.contact.merged, want one per fold", tenant, n)
		}
	}
}
