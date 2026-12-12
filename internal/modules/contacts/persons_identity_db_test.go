package contacts

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/ent/person"
)

// memCodes is an in-memory CodeStore.
type memCodes struct {
	mu    sync.Mutex
	hash  map[string]string
	tries map[string]int
	wait  map[string]bool
}

func newMemCodes() *memCodes {
	return &memCodes{hash: map[string]string{}, tries: map[string]int{}, wait: map[string]bool{}}
}
func (m *memCodes) Put(_ context.Context, k, h string, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hash[k], m.tries[k] = h, 0
	return nil
}
func (m *memCodes) Get(_ context.Context, k string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hash[k], nil
}
func (m *memCodes) Fail(_ context.Context, k string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tries[k]++
	return m.tries[k], nil
}
func (m *memCodes) Take(_ context.Context, k string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.hash[k]
	delete(m.hash, k)
	return ok, nil
}
func (m *memCodes) Allow(_ context.Context, k string, _ time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.wait[k] {
		return false, nil
	}
	m.wait[k] = true
	return true, nil
}

// TestIdentityChange_CodeToNewNumberChangesSharedPerson: two tenants link to one person; tenant A
// changes the phone with the code sent to the new number; tenant B then reads the new number
// through the person. A wrong code changes nothing, and a number another person holds is refused.
func TestIdentityChange_CodeToNewNumberChangesSharedPerson(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	ta, tb := uuid.New(), uuid.New()
	seedTenant(t, client, ta)
	seedTenant(t, client, tb)

	var sentTo, sentCode string
	svc.WithIdentityCodes(&IdentityCodes{
		Store:        newMemCodes(),
		SendWhatsApp: func(_ context.Context, to, code, _ string) error { sentTo, sentCode = to, code; return nil },
		SendEmail:    func(_ context.Context, to, code, _ string) error { sentTo, sentCode = to, code; return nil },
	})

	oldPhone, newPhone, otherPhone := "+25471100"+digits4(), "+25472200"+digits4(), "+25473300"+digits4()
	p, err := client.Person.Create().SetPhone(oldPhone).SetPhoneE164(oldPhone).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other, err := client.Person.Create().SetPhone(otherPhone).SetPhoneE164(otherPhone).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = client.OutboxEvent.Delete().Where(outboxevent.TenantIDIn(ta, tb)).Exec(bg)
		_, _ = client.Contact.Delete().Where(contact.TenantIDIn(ta, tb)).Exec(bg)
		_, _ = client.Person.Delete().Where(person.IDIn(p.ID, other.ID)).Exec(bg)
	})
	ca, err := client.Contact.Create().SetTenantID(ta).SetContactType("customer").SetLifecycleStage("customer").
		SetPhone(oldPhone).SetPersonID(p.ID).SetFirstName("Wanjiru").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := client.Contact.Create().SetTenantID(tb).SetContactType("customer").SetLifecycleStage("customer").
		SetPhone(oldPhone).SetPersonID(p.ID).SetFirstName("Shiru").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := svc.StartIdentityChange(ctx, ta, ca.ID, "phone", otherPhone); !errors.Is(err, ErrIdentityTaken) {
		t.Fatalf("a number another person holds: got %v, want ErrIdentityTaken", err)
	}
	if err := svc.StartIdentityChange(ctx, ta, ca.ID, "phone", newPhone); err != nil {
		t.Fatalf("start: %v", err)
	}
	if sentTo != newPhone || len(sentCode) != 6 {
		t.Fatalf("code went to %q (%q), want the new number", sentTo, sentCode)
	}
	if err := svc.StartIdentityChange(ctx, ta, ca.ID, "phone", newPhone); !errors.Is(err, ErrIdentityWait) {
		t.Fatalf("an immediate resend: got %v, want ErrIdentityWait", err)
	}
	wrong := "000000"
	if sentCode == wrong {
		wrong = "111111"
	}
	if _, err := svc.ConfirmIdentityChange(ctx, ta, ca.ID, "phone", newPhone, wrong); !errors.Is(err, ErrIdentityCode) {
		t.Fatalf("wrong code: got %v", err)
	}
	if _, err := svc.ConfirmIdentityChange(ctx, ta, ca.ID, "phone", otherPhone, sentCode); !errors.Is(err, ErrIdentityCode) {
		t.Fatalf("the code for one number must not confirm another: got %v", err)
	}
	if _, err := svc.ConfirmIdentityChange(ctx, ta, ca.ID, "phone", newPhone, sentCode); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := svc.ConfirmIdentityChange(ctx, ta, ca.ID, "phone", newPhone, sentCode); !errors.Is(err, ErrIdentityCode) {
		t.Fatalf("a code is single use: got %v", err)
	}

	got, err := client.Person.Get(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PhoneE164 == nil || *got.PhoneE164 != newPhone {
		t.Fatalf("person phone = %v, want %s", got.PhoneE164, newPhone)
	}
	// The stored copy at tenant B is synced too, not only the read-through view.
	stored, err := client.Contact.Get(ctx, cb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Phone == nil || *stored.Phone != newPhone || stored.PhoneSubscriberDigits == nil ||
		*stored.PhoneSubscriberDigits != nationalSubscriberDigits(newPhone) {
		t.Fatalf("tenant B's stored copy = %v / %v, want the new number", stored.Phone, stored.PhoneSubscriberDigits)
	}
	rb, err := svc.Get(ctx, tb, cb.ID)
	if err != nil {
		t.Fatal(err)
	}
	svc.ReadThrough(ctx, rb)
	if rb.Phone == nil || *rb.Phone != newPhone {
		t.Fatalf("tenant B reads %v, want the new number through the person", rb.Phone)
	}
	if *rb.FirstName != "Shiru" {
		t.Fatalf("the name is the tenant's own label: got %s", *rb.FirstName)
	}
}

// TestIdentityConflict_ListedAndResolved: a flagged contact is listed, keeps its own copy on read,
// and the owner's decision relinks it and clears the flag.
func TestIdentityConflict_ListedAndResolved(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	tid := uuid.New()
	seedTenant(t, client, tid)
	phone, email := "+25474400"+digits4(), "c"+suffix4()+"@example.com"
	byPhone, err := client.Person.Create().SetPhone(phone).SetPhoneE164(phone).SetEmail("someone@example.com").
		SetEmailNormalized("someone" + suffix4() + "@example.com").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byEmail, err := client.Person.Create().SetEmail(email).SetEmailNormalized(email).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(bg)
		_, _ = client.Person.Delete().Where(person.IDIn(byPhone.ID, byEmail.ID)).Exec(bg)
	})
	c, err := client.Contact.Create().SetTenantID(tid).SetContactType("customer").SetLifecycleStage("customer").
		SetPhone(phone).SetEmail(email).SetPersonID(byPhone.ID).
		SetMetadata(conflictMeta(linkResult{PersonID: byPhone.ID, ConflictPersonID: byEmail.ID})).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	rows, total, err := svc.ListIdentityConflicts(ctx, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.ContactID == c.ID {
			found = r.EmailPersonID == byEmail.ID.String()
		}
	}
	if !found || total < 1 {
		t.Fatalf("the flagged contact is not listed with its email person (total %d)", total)
	}

	read, _ := svc.Get(ctx, tid, c.ID)
	svc.ReadThrough(ctx, read)
	if read.Email == nil || *read.Email != email {
		t.Fatalf("a flagged contact keeps its own email on read, got %v", read.Email)
	}

	if _, err := svc.ResolveIdentityConflict(ctx, c.ID, ResolveUseEmail, "customer confirmed by phone", "owner@test"); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	after, _ := client.Contact.Get(ctx, c.ID)
	if after.PersonID == nil || *after.PersonID != byEmail.ID {
		t.Fatalf("person = %v, want the email's person", after.PersonID)
	}
	if hasIdentityConflict(after) || after.Metadata["identity_conflict_resolved"] == nil {
		t.Fatalf("flag not cleared or decision not recorded: %v", after.Metadata)
	}
	if _, err := svc.ResolveIdentityConflict(ctx, c.ID, ResolveKeepPhone, "again", "owner@test"); !errors.Is(err, ErrConflictNotFound) {
		t.Fatalf("a resolved conflict: got %v", err)
	}
}

// suffix4 keeps test numbers and emails unique across runs on a shared database.
func suffix4() string { return uuid.NewString()[:4] }

// digits4 keeps test phone numbers unique across runs: four digits.
func digits4() string { return fmt.Sprintf("%04d", time.Now().UnixNano()%10000) }
