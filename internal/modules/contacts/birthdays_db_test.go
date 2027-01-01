package contacts

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
)

// TestBulkImportUpdateExisting: with update_existing a matched contact gets only the fields it
// lacks (birthday, names, email, alt phone), its own values are never replaced, and the row
// reports "updated". Without the option the same row stays "existing" and nothing changes.
func TestBulkImportUpdateExisting(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	tid := uuid.New()
	seedTenant(t, client, tid)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = client.OutboxEvent.Delete().Where(outboxevent.TenantID(tid)).Exec(bg)
		_, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(bg)
	})

	phoneA := "+25471" + digits4() + "001"
	phoneB := "+25471" + digits4() + "002"
	bare, err := client.Contact.Create().SetTenantID(tid).SetPhone(phoneA).
		SetPhoneSubscriberDigits(nationalSubscriberDigits(phoneA)).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	full, err := client.Contact.Create().SetTenantID(tid).SetPhone(phoneB).
		SetPhoneSubscriberDigits(nationalSubscriberDigits(phoneB)).
		SetFirstName("Wanjiku").SetLastName("Kamau").
		SetBirthMonth(7).SetBirthDay(1).
		SetMetadata(map[string]any{MetaAltPhone: "+254700000001"}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	email := "w" + suffix4() + "@example.com"
	rows := []BulkImportRow{
		{ExternalRef: "bare", Phone: strPtr("0" + nationalSubscriberDigits(phoneA)), FirstName: strPtr("Achieng"),
			LastName: strPtr("Otieno"), Email: &email, Birthday: &Birthday{Month: 3, Day: 14}, AltPhone: "+254700000009"},
		{ExternalRef: "full", Phone: &phoneB, FirstName: strPtr("Other"), LastName: strPtr("Name"),
			Birthday: &Birthday{Month: 12, Day: 25, Year: intPtr(1990)}, AltPhone: "+254700000002"},
		{ExternalRef: "bad", Phone: strPtr("+254719999999"), Invalid: "birthday day 30 does not exist in month 2"},
	}

	// Without the option nothing changes.
	res, err := svc.BulkImport(ctx, tid, rows[:2], BulkImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Existing != 2 || res.Updated != 0 {
		t.Fatalf("plain import: %+v", res)
	}
	if got, _ := client.Contact.Get(ctx, bare.ID); got.BirthMonth != nil || got.FirstName != nil {
		t.Fatalf("plain import changed the contact: %+v", got)
	}

	res, err = svc.BulkImport(ctx, tid, rows, BulkImportOptions{UpdateExisting: true})
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]string{}
	for _, r := range res.Results {
		status[r.ExternalRef] = r.Status
	}
	if status["bare"] != StatusUpdated || status["full"] != StatusExisting || status["bad"] != StatusFailed {
		t.Fatalf("statuses = %v", status)
	}
	if res.Updated != 1 || res.Existing != 1 || res.Failed != 1 || res.Created != 0 {
		t.Fatalf("counts = %+v", res)
	}

	got, err := client.Contact.Get(ctx, bare.ID)
	if err != nil {
		t.Fatal(err)
	}
	if deref(got.FirstName) != "Achieng" || deref(got.LastName) != "Otieno" || deref(got.Email) != email {
		t.Fatalf("empty fields not filled: %+v", got)
	}
	if got.BirthMonth == nil || *got.BirthMonth != 3 || *got.BirthDay != 14 || got.BirthYear != nil {
		t.Fatalf("birthday not filled: %+v", got)
	}
	if got.Metadata[MetaAltPhone] != "+254700000009" {
		t.Fatalf("alt phone not kept: %v", got.Metadata)
	}

	kept, err := client.Contact.Get(ctx, full.ID)
	if err != nil {
		t.Fatal(err)
	}
	if deref(kept.FirstName) != "Wanjiku" || deref(kept.LastName) != "Kamau" ||
		*kept.BirthMonth != 7 || *kept.BirthDay != 1 || kept.BirthYear != nil ||
		kept.Metadata[MetaAltPhone] != "+254700000001" {
		t.Fatalf("existing values were overwritten: %+v", kept)
	}

	// A contact matched by email with no phone takes the row's phone, normalised for later dedup.
	onlyEmail := "e" + suffix4() + "@example.com"
	emailOnly, err := client.Contact.Create().SetTenantID(tid).SetEmail(onlyEmail).
		SetEmailNormalized(normalizeEmail(onlyEmail)).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	phoneC := "+25471" + digits4() + "003"
	res, err = svc.BulkImport(ctx, tid, []BulkImportRow{{ExternalRef: "email-only", Email: &onlyEmail, Phone: &phoneC}},
		BulkImportOptions{UpdateExisting: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 || res.Created != 0 {
		t.Fatalf("email-only counts = %+v", res)
	}
	filled, err := client.Contact.Get(ctx, emailOnly.ID)
	if err != nil {
		t.Fatal(err)
	}
	if deref(filled.Phone) != phoneC || deref(filled.PhoneSubscriberDigits) != nationalSubscriberDigits(phoneC) {
		t.Fatalf("phone not filled: phone %q digits %q", deref(filled.Phone), deref(filled.PhoneSubscriberDigits))
	}
}

// TestBirthdaysPagination: the birthday list pages by id, honours the limit, and leaves out other
// days, other tenants, erased contacts and contacts who turned marketing off.
func TestBirthdaysPagination(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	tid, other := uuid.New(), uuid.New()
	seedTenant(t, client, tid)
	seedTenant(t, client, other)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = client.Contact.Delete().Where(contact.TenantIDIn(tid, other)).Exec(bg)
	})
	mk := func(tenant uuid.UUID, month, day int, subscribed bool, meta map[string]any) *ent.Contact {
		c, err := client.Contact.Create().SetTenantID(tenant).
			SetEmail("b" + suffix4() + "@example.com").SetSubscribedSms(subscribed).
			SetBirthMonth(month).SetBirthDay(day).SetMetadata(meta).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	want := map[uuid.UUID]bool{}
	for i := 0; i < 5; i++ {
		want[mk(tid, 3, 14, true, map[string]any{}).ID] = true
	}
	mk(tid, 3, 15, true, map[string]any{})                                                         // another day
	mk(other, 3, 14, true, map[string]any{})                                                       // another tenant
	want[mk(tid, 3, 14, false, map[string]any{}).ID] = true                                        // never asked: greeted by default
	mk(tid, 3, 14, false, map[string]any{OptedOutKey: map[string]any{"email": "x", "phone": "x"}}) // turned it off
	mk(tid, 3, 14, true, map[string]any{"erased_at": "2026-12-01T00:00:00Z"})                      // erased
	want[mk(tid, 3, 14, false, map[string]any{"consent_source": "meta_lead_form"}).ID] = true      // lead form

	seen := map[uuid.UUID]bool{}
	var after *uuid.UUID
	var last uuid.UUID
	pages := 0
	for {
		rows, next, err := svc.Birthdays(ctx, tid, 3, 14, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if len(rows) > 2 {
			t.Fatalf("page of %d rows, limit 2", len(rows))
		}
		for _, r := range rows {
			if seen[r.ID] {
				t.Fatalf("contact %s returned twice", r.ID)
			}
			if r.ID.String() <= last.String() && last != uuid.Nil {
				t.Fatalf("ids not ascending: %s after %s", r.ID, last)
			}
			seen[r.ID], last = true, r.ID
		}
		if next == "" {
			break
		}
		id := uuid.MustParse(next)
		after = &id
		if pages > 10 {
			t.Fatal("pagination did not end")
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("got %d contacts, want %d", len(seen), len(want))
	}
	for id := range want {
		if !seen[id] {
			t.Fatalf("missing contact %s", id)
		}
	}
	if pages < 3 {
		t.Fatalf("pages = %d, want at least 3 for 7 rows at limit 2", pages)
	}
}
