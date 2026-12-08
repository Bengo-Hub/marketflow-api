package worker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// A new contact has no marketing consent (subscribed_* false), which is not an opt-out; only a
// recorded unsubscribe is (2026-12-08: every Meta lead's follow-up was cancelled as unsubscribed).
func TestContactOptOutsNeedARecordedOptOut(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Opt " + tid.String()).SetSlug("opt-" + tid.String()).SaveX(ctx)
	email, phone := "jane-"+tid.String()[:6]+"@example.com", "+254712345678"
	db.Contact.Create().SetTenantID(tid).SetEmail(email).SetPhone(phone).SetFirstName("Jane").
		SetEmailNormalized(email).SetPhoneSubscriberDigits(lastNine(phone)).
		SetSubscribedEmail(false).SetSubscribedSms(false).SaveX(ctx)

	if e, p := contactOptOuts(ctx, db, tid, email, phone); e || p {
		t.Fatalf("no consent is not an opt-out: email %v phone %v", e, p)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := contacts.MarkOptedOut(ctx, db, tid, "phone", lastNine(phone), now); err != nil {
		t.Fatal(err)
	}
	if e, p := contactOptOuts(ctx, db, tid, email, phone); e || !p {
		t.Fatalf("a STOP opts the phone out only: email %v phone %v", e, p)
	}
	if err := contacts.MarkOptedOut(ctx, db, tid, "email", email, now); err != nil {
		t.Fatal(err)
	}
	if e, _ := contactOptOuts(ctx, db, tid, email, phone); !e {
		t.Fatal("an unsubscribe link opts the email out")
	}
}
