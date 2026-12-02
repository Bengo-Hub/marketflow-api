package leads

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// Every entry point goes through Capture, so a known customer is never a new lead from any of
// them: the submission lands on their contact as an activity tagged with the entry source, and no
// event (lead.created, NewLead conversion) is queued. A lead-stage contact still becomes a lead.
func TestCaptureKnownCustomerAcrossSources(t *testing.T) {
	svc, db := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedLeadsTenant(t, db)
	t.Cleanup(func() {
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
	})
	cust := db.Contact.Create().SetTenantID(tid).SetEmail("cust@shop.example").SetEmailNormalized("cust@shop.example").
		SetPhone("0700 111 222").SetPhoneSubscriberDigits("700111222").SetContactType("customer").SaveX(ctx)
	db.Contact.Create().SetTenantID(tid).SetEmail("prospect@shop.example").SetEmailNormalized("prospect@shop.example").
		SetContactType("prospect").ExecX(ctx)

	sources := []string{"funnel", "website_widget", "profile_page", "booking", "assistant_booking", "meta_lead_ad",
		"tiktok_lead_ad", "google_ad", "ctwa", "inbox", "pos_sync", "ordering_sync", "manual"}
	for i, src := range sources {
		email, phone := "cust@shop.example", ""
		if i%2 == 1 {
			email, phone = "", "+254 700 111 222" // matched on the phone alone
		}
		in := CreateInput{TenantID: tid, Source: src, LeadType: "customer"}
		if email != "" {
			in.Email = &email
		}
		if phone != "" {
			in.Phone = &phone
		}
		res, err := svc.Capture(ctx, in)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if res.Lead != nil || res.Created || !res.Match.IsCustomer || res.Match.ContactID != cust.ID || res.ActivityID == uuid.Nil {
			t.Fatalf("%s: %+v", src, res)
		}
		act := db.Activity.GetX(ctx, res.ActivityID)
		if act.EntityType != "contact" || act.EntityID != cust.ID || act.Metadata["entry_source"] != src ||
			act.Metadata[contacts.MetaExistingCustomer] != true {
			t.Fatalf("%s: activity %+v", src, act)
		}
	}
	if n := db.Lead.Query().Where(lead.TenantID(tid)).CountX(ctx); n != 0 {
		t.Fatalf("known customer made %d leads", n)
	}
	if n := db.OutboxEvent.Query().Where(outboxevent.TenantID(tid)).CountX(ctx); n != 0 {
		t.Fatalf("known customer queued %d events", n)
	}

	// A prospect contact is not a customer: a lead as usual, with the match kept for the meeting.
	email := "prospect@shop.example"
	res, err := svc.Capture(ctx, CreateInput{TenantID: tid, Source: "funnel", LeadType: "customer", Email: &email})
	if err != nil || res.Lead == nil || !res.Created || res.Match.IsCustomer || !res.Match.Found() {
		t.Fatalf("prospect %+v %v", res, err)
	}
}

// A booking by a known customer (here a tenant owner on the platform CRM) makes no lead and no
// lead.created; their existing lead is reused and tagged, and qualifying never moves a lead
// back from converted. A stranger still becomes a new lead.
func TestCaptureBookingKnownCustomer(t *testing.T) {
	svc, db := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedLeadsTenant(t, db)
	t.Cleanup(func() { _, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx) })
	owner := db.Contact.Create().SetTenantID(tid).SetEmail("owner@biz.example").SetEmailNormalized("owner@biz.example").
		SetLifecycleStage("customer").SetMetadata(map[string]any{contacts.MetaLinkedTenantID: "t-1", contacts.MetaLinkedTenantSlug: "biz"}).SaveX(ctx)

	in := func(email, phone string) CreateInput {
		name := "Jacinta"
		return CreateInput{TenantID: tid, Source: "booking", LeadType: "customer", Email: &email, Phone: &phone,
			FirstName: &name, RequireContact: true}
	}
	bc, err := svc.CaptureBooking(ctx, in("Owner@Biz.example", "0711 222 333"))
	if err != nil {
		t.Fatal(err)
	}
	if bc.Lead != nil || bc.Created || !bc.Match.IsCustomer || bc.ContactID() == nil || *bc.ContactID() != owner.ID ||
		bc.Match.LinkedTenantSlug != "biz" {
		t.Fatalf("known customer capture %+v", bc)
	}
	if n := db.Lead.Query().Where(lead.TenantID(tid)).CountX(ctx); n != 0 {
		t.Fatalf("known customer made %d leads", n)
	}
	if n := db.OutboxEvent.Query().Where(outboxevent.TenantID(tid)).CountX(ctx); n != 0 {
		t.Fatalf("known customer emitted %d events (lead.created or a conversion)", n)
	}

	// The owner's existing, converted lead is reused and tagged, and stays converted.
	email := "owner@biz.example"
	old := db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SetEmail(email).SetStatus("converted").SaveX(ctx)
	bc, err = svc.CaptureBooking(ctx, in(email, "0711 222 333"))
	if err != nil || bc.Lead == nil || bc.Lead.ID != old.ID || bc.Lead.Metadata[contacts.MetaExistingCustomer] != true ||
		bc.Lead.Metadata["contact_id"] != owner.ID.String() {
		t.Fatalf("reuse %+v %v", bc, err)
	}
	if err := svc.QualifyIfOpen(ctx, tid, old.ID); err != nil {
		t.Fatal(err)
	}
	if s := db.Lead.GetX(ctx, old.ID).Status; s != "converted" {
		t.Fatalf("qualify downgraded a converted lead to %s", s)
	}

	// A stranger is a new lead, qualified once they book.
	bc, err = svc.CaptureBooking(ctx, in("new@person.example", "0733 444 555"))
	if err != nil || bc.Lead == nil || !bc.Created || bc.Match.Found() {
		t.Fatalf("stranger %+v %v", bc, err)
	}
	if err := svc.QualifyIfOpen(ctx, tid, bc.Lead.ID); err != nil {
		t.Fatal(err)
	}
	if s := db.Lead.GetX(ctx, bc.Lead.ID).Status; s != "qualified" {
		t.Fatalf("new booking lead status %s", s)
	}
}
