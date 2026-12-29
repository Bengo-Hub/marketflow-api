package worker

import (
	"context"
	"testing"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/activities"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

func saleEvent(t *testing.T, aggregate, kind string, tenantID uuid.UUID, payload map[string]any) fakeMsg {
	t.Helper()
	raw, err := eventslib.NewEvent(kind, aggregate, uuid.New(), tenantID, payload).ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	return fakeMsg{data: raw}
}

func seedBuyer(t *testing.T, db *ent.Client, tid uuid.UUID, digits string) (*ent.Contact, *ent.Lead) {
	t.Helper()
	ctx := context.Background()
	c := db.Contact.Create().SetTenantID(tid).SetPhone("+254" + digits).SetPhoneSubscriberDigits(digits).SaveX(ctx)
	return c, db.Lead.Create().SetTenantID(tid).SetPhone("0" + digits).SetStatus("contacted").SaveX(ctx)
}

// A till sale carries total_amount and its own date: the timeline shows the real amount, the
// buyer's order is counted once however often the event comes, and their lead becomes a customer.
func TestPOSSaleMakesACustomer(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "crm-sale")
	t.Cleanup(func() {
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
	})
	c, l := seedBuyer(t, db, tid, "712000101")
	h := &POSSaleFinalizedHandler{db: db, svc: activities.NewService(db, zap.NewNop()), leads: leads.NewService(db, zap.NewNop()), logger: zap.NewNop()}
	day := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	sale := saleEvent(t, "pos", "sale.finalized", tid, map[string]any{"order_id": "o-1", "order_number": "S-1",
		"crm_contact_id": c.ID.String(), "total_amount": 1250.5, "currency": "KES", "sale_date": day.Format(time.RFC3339)})
	for range 2 {
		if err := h.Handle(ctx, sale); err != nil {
			t.Fatal(err)
		}
	}
	a := db.Activity.Query().Where(activity.TenantID(tid)).OnlyX(ctx)
	if a.Body == nil || *a.Body != "POS sale S-1: KES 1250.50" || !a.PerformedAt.Equal(day) {
		t.Errorf("timeline %v at %v", a.Body, a.PerformedAt)
	}
	got := db.Contact.GetX(ctx, c.ID)
	if got.TotalOrders != 1 || got.LastOrderAt == nil || !got.LastOrderAt.Equal(day) || got.LifecycleStage != "customer" {
		t.Errorf("buyer: %d orders, last %v, %s", got.TotalOrders, got.LastOrderAt, got.LifecycleStage)
	}
	if s := db.Lead.GetX(ctx, l.ID).Status; s != "converted" {
		t.Errorf("lead %s", s)
	}
	// An earlier sale that arrives later is counted, and the newest date stays.
	late := saleEvent(t, "pos", "sale.finalized", tid, map[string]any{"order_id": "o-0", "order_number": "S-0",
		"crm_contact_id": c.ID.String(), "total_amount": 10, "currency": "KES", "sale_date": day.Add(-48 * time.Hour).Format(time.RFC3339)})
	if err := h.Handle(ctx, late); err != nil {
		t.Fatal(err)
	}
	if got = db.Contact.GetX(ctx, c.ID); got.TotalOrders != 2 || !got.LastOrderAt.Equal(day) {
		t.Errorf("after an older sale: %d orders, last %v", got.TotalOrders, got.LastOrderAt)
	}
}

// Treasury names a payer by email or phone, never by contact. A payment for a till or shop sale is
// left to that sale's own event.
func TestPaymentMakesACustomer(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "crm-payment")
	t.Cleanup(func() {
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
	})
	c, l := seedBuyer(t, db, tid, "712000102")
	h := &TreasuryPaymentSucceededHandler{db: db, svc: activities.NewService(db, zap.NewNop()), leads: leads.NewService(db, zap.NewNop()), logger: zap.NewNop()}
	pay := func(intent, source, phone, email string) {
		t.Helper()
		if err := h.Handle(ctx, saleEvent(t, "treasury", "payment.succeeded", tid, map[string]any{"intent_id": intent, "reference_id": "INV-1",
			"amount": "1500.00", "currency": "KES", "payment_method": "mpesa", "source_service": source, "customer_email": email,
			"metadata": map[string]any{"customer_phone": phone}})); err != nil {
			t.Fatal(err)
		}
	}
	pay("i-1", "pos", "254712000102", "")
	pay("i-2", "invoicing", "254799000000", "nobody@example.com")
	pay("i-3", "invoicing", "", "")
	if n := db.Activity.Query().Where(activity.TenantID(tid)).CountX(ctx); n != 0 || db.Lead.GetX(ctx, l.ID).Status != "contacted" {
		t.Fatalf("%d entries from payments that are not this buyer's", n)
	}
	pay("i-4", "invoicing", "254712000102", "")
	a := db.Activity.Query().Where(activity.TenantID(tid)).OnlyX(ctx)
	if a.EntityID != c.ID || a.Subject == nil || *a.Subject != "Payment KES 1500.00 via mpesa" {
		t.Errorf("payment entry %v", a)
	}
	if s := db.Lead.GetX(ctx, l.ID).Status; s != "converted" {
		t.Errorf("lead %s", s)
	}
	// A lead without a contact is a customer too.
	alone := db.Lead.Create().SetTenantID(tid).SetEmail("Grace@Example.com").SetStatus("new").SaveX(ctx)
	pay("i-5", "invoicing", "", "grace@example.com")
	if s := db.Lead.GetX(ctx, alone.ID).Status; s != "converted" {
		t.Errorf("lead without a contact %s", s)
	}
}

func TestSaleDay(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"":                     now,
		"yesterday":            now,
		"2026-12-28T09:00:00Z": time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC),
		"2027-01-28T09:00:00Z": now,
		"0001-01-01T00:00:00Z": now,
	} {
		if got := saleDay(in, now); !got.Equal(want) {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}
