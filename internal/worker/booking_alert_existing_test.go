package worker

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A known customer's booking has a contact and no lead: it still counts as a visitor's booking, and
// the email says an existing customer booked and links to the contact.
func TestBookingAlertExistingCustomer(t *testing.T) {
	tz := "Africa/Nairobi"
	tn := &ent.Tenant{Timezone: &tz, Slug: "codevertex"}
	cid := uuid.New()
	m := &ent.ScheduledMeeting{ScheduledAt: time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC), ContactID: &cid,
		AttendeeEmail: strPtr("owner@biz.example"),
		Metadata:      map[string]any{"existing_customer": true, "contact_id": cid.String(), "linked_tenant_slug": "biz"}}
	c := &ent.Contact{ID: cid, FirstName: strPtr("Jacinta"), Phone: strPtr("0712345678")}
	l := contactAsLead(c, m)
	if !visitorBooked(m, l.Source) {
		t.Fatal("a known customer's booking must reach the team")
	}
	h := &NewLeadAlertHandler{appURL: "https://app"}
	subject, body := bookingAlertText(m, l, tn, h.contactLink(tn, cid))
	if !strings.HasPrefix(subject, "Existing customer call booked: Jacinta") {
		t.Fatalf("subject %q", subject)
	}
	for _, want := range []string{"Existing customer (business biz).", "Phone: 0712345678",
		"Open the contact: https://app/codevertex/contacts/" + cid.String()} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Open the lead") {
		t.Errorf("no lead to open:\n%s", body)
	}
	// The team adding a call with a contact for itself is not a visitor's booking.
	plain := &ent.ScheduledMeeting{ContactID: &cid, Metadata: map[string]any{}}
	if visitorBooked(plain, contactAsLead(c, plain).Source) {
		t.Fatal("a team-made contact meeting must not alert")
	}
}
