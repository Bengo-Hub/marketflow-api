package tenant

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// A tenant owner lands in the platform CRM as a linked customer with the normalised dedup keys; an
// owner already there (saved before the keys existed) is patched, never copied; and a booking
// from that owner matches them as an existing customer.
func TestUpsertPlatformCustomerNormalisesAndPatches(t *testing.T) {
	db := openProfileDB(t)
	ctx := context.Background()
	pid := uuid.New()
	pslug := "plat-" + pid.String()[:8]
	db.Tenant.Create().SetID(pid).SetName("Platform " + pslug).SetSlug(pslug).SetStatus("active").ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Contact.Delete().Where(contact.TenantID(pid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(pid).Exec(ctx)
	})
	s := &Syncer{client: db, platformTenantSlug: pslug, logger: zap.NewNop()}
	remote := func(id, slug, email, phone string) *authTenant {
		var r authTenant
		raw, _ := json.Marshal(map[string]any{"id": id, "slug": slug, "status": "active",
			"owner": map[string]any{"first_name": "Jacinta", "email": email, "phone": phone}})
		_ = json.Unmarshal(raw, &r)
		return &r
	}

	// New owner: created with keys, lifecycle customer and the tenant link.
	t1 := uuid.NewString()
	s.upsertPlatformCustomer(ctx, remote(t1, "biz-one", "New.Owner@Example.com", "0712 000 111"))
	c := db.Contact.Query().Where(contact.TenantID(pid)).OnlyX(ctx)
	if c.EmailNormalized == nil || *c.EmailNormalized != "new.owner@example.com" || c.PhoneSubscriberDigits == nil ||
		*c.PhoneSubscriberDigits != "712000111" || c.LifecycleStage != "customer" ||
		c.Metadata[contacts.MetaLinkedTenantID] != t1 || c.Metadata[contacts.MetaLinkedTenantSlug] != "biz-one" ||
		c.Metadata[contacts.MetaPlatformRole] != contacts.RoleTenantOwner {
		t.Fatalf("new owner contact %+v", c)
	}
	// Synced again (Refresh): still one contact.
	s.upsertPlatformCustomer(ctx, remote(t1, "biz-one", "new.owner@example.com", "+254712000111"))
	if n := db.Contact.Query().Where(contact.TenantID(pid)).CountX(ctx); n != 1 {
		t.Fatalf("resync made %d contacts", n)
	}

	// An older row with no keys and lifecycle lead is patched.
	old := db.Contact.Create().SetTenantID(pid).SetEmail("Old.Owner@Example.com").SetContactType("prospect").
		SetMetadata(map[string]any{"note": "kept"}).SaveX(ctx)
	t2 := uuid.NewString()
	s.upsertPlatformCustomer(ctx, remote(t2, "biz-two", "old.owner@example.com", ""))
	got := db.Contact.GetX(ctx, old.ID)
	if got.EmailNormalized == nil || *got.EmailNormalized != "old.owner@example.com" || got.LifecycleStage != "customer" ||
		got.Metadata["note"] != "kept" || got.Metadata[contacts.MetaLinkedTenantSlug] != "biz-two" {
		t.Fatalf("patched owner %+v", got)
	}
	if n := db.Contact.Query().Where(contact.TenantID(pid)).CountX(ctx); n != 2 {
		t.Fatalf("patch made a copy: %d contacts", n)
	}

	// The booking match: a customer, with the business's slug.
	m, err := contacts.MatchKnown(ctx, db, pid, " OLD.owner@example.com ", "")
	if err != nil || !m.IsCustomer || m.ContactID != old.ID || m.LinkedTenantSlug != "biz-two" {
		t.Fatalf("match %+v %v", m, err)
	}
	if md := m.Metadata(); md[contacts.MetaExistingCustomer] != true || md["contact_id"] != old.ID.String() {
		t.Fatalf("match metadata %v", md)
	}
	m, _ = contacts.MatchKnown(ctx, db, pid, "", "+254 712 000 111")
	if m.ContactID != c.ID || !m.IsCustomer {
		t.Fatalf("phone match %+v", m)
	}
	if m, _ = contacts.MatchKnown(ctx, db, pid, "nobody@example.com", ""); m.Found() || m.Metadata() != nil {
		t.Fatalf("stranger matched %+v", m)
	}
}

// The fixup fills missing keys and leaves a key another contact holds empty.
func TestFillContactKeys(t *testing.T) {
	db := openProfileDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Fill " + tid.String()).SetSlug("fill-" + tid.String()[:8]).SetStatus("active").ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	a := db.Contact.Create().SetTenantID(tid).SetEmail("A@Example.com").SetPhone("0722 333 444").SaveX(ctx)
	dup := db.Contact.Create().SetTenantID(tid).SetEmail("a@example.com ").SaveX(ctx)
	if _, _, err := FillContactKeys(ctx, db); err != nil {
		t.Fatal(err)
	}
	a = db.Contact.GetX(ctx, a.ID)
	dup = db.Contact.GetX(ctx, dup.ID)
	if a.PhoneSubscriberDigits == nil || *a.PhoneSubscriberDigits != "722333444" {
		t.Fatalf("phone key %+v", a)
	}
	// One holder of the email key: whichever came first by id.
	if (a.EmailNormalized == nil) == (dup.EmailNormalized == nil) {
		t.Fatalf("email key holders: %v %v", a.EmailNormalized, dup.EmailNormalized)
	}
}
