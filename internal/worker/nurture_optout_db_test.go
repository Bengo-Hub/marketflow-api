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

	if e, p, err := contactOptOuts(ctx, db, tid, email, phone); err != nil || e || p {
		t.Fatalf("no consent is not an opt-out: email %v phone %v, %v", e, p, err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := contacts.MarkOptedOut(ctx, db, tid, "phone", lastNine(phone), now); err != nil {
		t.Fatal(err)
	}
	if e, p, err := contactOptOuts(ctx, db, tid, email, phone); err != nil || e || !p {
		t.Fatalf("a STOP opts the phone out only: email %v phone %v, %v", e, p, err)
	}
	if err := contacts.MarkOptedOut(ctx, db, tid, "email", email, now); err != nil {
		t.Fatal(err)
	}
	if e, _, err := contactOptOuts(ctx, db, tid, email, phone); err != nil || !e {
		t.Fatalf("an unsubscribe link opts the email out: %v, %v", e, err)
	}

	// The database does not answer: nobody is written to on a guess.
	gone, stop := context.WithCancel(ctx)
	stop()
	if e, p, err := contactOptOuts(gone, db, tid, "other@example.com", ""); err == nil || !e || !p {
		t.Fatalf("a failed read must stop the message: email %v phone %v, %v", e, p, err)
	}
	if _, _, err := contactOptOuts(gone, db, tid, "", phone); err == nil {
		t.Fatal("a failed read of the phone must be an error too")
	}
}
