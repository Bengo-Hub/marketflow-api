package contacts

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// Who gets offers and who gets greetings, with the default on and off, and why (owner, 1 January
// 2027: greetings until the person turns them off, offers only after a yes).
func TestMarketingOf(t *testing.T) {
	lead := uuid.New()
	meta := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	stop := map[string]any{"phone": "2026-12-24T06:18:29Z"}
	cases := []struct {
		name               string
		c                  *ent.Contact
		emailOn, phoneOn   string // basis with the default on
		emailOff, phoneOff string // basis with the default off
		offers             bool   // offers by phone, whatever the default
		greetOn, greetOff  bool   // greetings by phone with the default on, off
	}{
		{"never asked", &ent.Contact{ContactType: "customer"}, BasisDefault, BasisDefault, BasisNotAgreed, BasisNotAgreed, false, true, false},
		{"agreed", &ent.Contact{ContactType: "customer", SubscribedEmail: true, SubscribedSms: true, Metadata: meta("consent_source", "hadia_consent")},
			BasisAgreed, BasisAgreed, BasisAgreed, BasisAgreed, true, true, true},
		{"on with no record", &ent.Contact{ContactType: "customer", SubscribedSms: true}, BasisDefault, BasisUnrecorded, BasisNotAgreed, BasisUnrecorded, true, true, true},
		{"replied STOP", &ent.Contact{ContactType: "customer", Metadata: meta(OptedOutKey, stop)}, BasisDefault, BasisTurnedOff, BasisNotAgreed, BasisTurnedOff, false, false, false},
		{"agreed, then off everywhere", &ent.Contact{ContactType: "customer", Metadata: meta("consent_source", "checkout_opt_in")},
			BasisTurnedOff, BasisTurnedOff, BasisTurnedOff, BasisTurnedOff, false, false, false},
		{"prospect never asked", &ent.Contact{ContactType: "prospect"}, BasisNotAgreed, BasisNotAgreed, BasisNotAgreed, BasisNotAgreed, false, false, false},
		{"lead form", &ent.Contact{ContactType: "prospect", LeadID: &lead}, BasisAgreed, BasisAgreed, BasisAgreed, BasisAgreed, true, true, true},
	}
	for _, tc := range cases {
		e, p := MarketingOf(tc.c, true)
		if e.Basis != tc.emailOn || p.Basis != tc.phoneOn || p.Offers != tc.offers || p.Greetings != tc.greetOn {
			t.Errorf("%s, default on: email %+v phone %+v", tc.name, e, p)
		}
		e, p = MarketingOf(tc.c, false)
		if e.Basis != tc.emailOff || p.Basis != tc.phoneOff || p.Offers != tc.offers || p.Greetings != tc.greetOff {
			t.Errorf("%s, default off: email %+v phone %+v", tc.name, e, p)
		}
	}
}

// Turning marketing off is recorded, whoever does it, and then the default never applies.
func TestTurningOffIsRecorded(t *testing.T) {
	off, on := false, true
	c := &ent.Contact{ContactType: "customer", Metadata: map[string]any{"source": "hadia"}}
	agreed := &ent.Contact{ContactType: "customer", SubscribedSms: true, Metadata: map[string]any{"consent_source": "hadia_consent"}}
	if got := newlyOff(agreed, UpdateInput{SubscribedEmail: &off, SubscribedSMS: &off}, true); len(got) != 1 || got[0] != "phone" {
		t.Fatalf("staff turned SMS and WhatsApp off: %v", got)
	}
	for _, def := range []bool{true, false} {
		if got := newlyOff(c, UpdateInput{SubscribedEmail: &off, SubscribedSMS: &off}, def); len(got) != 0 {
			t.Fatalf("an unchanged form turns nothing off, greetings included (default %v): %v", def, got)
		}
	}
	if got := newlyOff(c, UpdateInput{SubscribedEmail: &on}, true); len(got) != 0 {
		t.Fatalf("turning on records no opt-out: %v", got)
	}
	for _, def := range []bool{true, false} {
		got := newlyOff(c, UpdateInput{OptedOut: true}, def)
		if len(got) != 2 {
			t.Fatalf("the person said no themselves (default %v): %v", def, got)
		}
		after := &ent.Contact{ContactType: "customer", Metadata: withOptOut(c.Metadata, got, time.Now())}
		if e, p := MarketingOf(after, true); e.Offers || p.Offers || e.Greetings || p.Greetings {
			t.Fatal("a person who turned it off is never offered anything or greeted by default")
		}
		if after.Metadata["source"] != "hadia" || c.Metadata[OptedOutKey] != nil {
			t.Fatal("the other metadata stays, and the row read is not changed in place")
		}
		if again := newlyOff(after, UpdateInput{OptedOut: true}, true); len(again) != 0 {
			t.Fatalf("already off: %v", again)
		}
	}
}

// The contact screen shows the offers switch off for a customer who only gets greetings, so staff can
// switch it on once the person agrees, and saving the form unchanged records nothing.
func TestContactViewOffersNeedAYes(t *testing.T) {
	v := contactView(&ent.Contact{ContactType: "customer"}, true)
	if v.SubscribedEmail || v.SubscribedSMS || v.MarketingBasis["email"] != BasisDefault {
		t.Fatalf("never asked: %+v", v)
	}
}

// A verified sign-in fills what a contact lacks and replaces only a placeholder email.
func TestMissingDetails(t *testing.T) {
	str := func(v string) *string { return &v }
	jed := &ent.Contact{FirstName: str("Jedidah"), Phone: str("+254700000051"), Email: str("p254700000051@placeholder.local")}
	up, ok := missingDetails(jed, "jed@gmail.com", "+254700000051", str("Jed"), nil)
	if !ok || up.Email == nil || *up.Email != "jed@gmail.com" || up.Phone != nil || up.FirstName != nil {
		t.Fatalf("the real email takes the placeholder's place, nothing else changes: %+v", up)
	}
	if _, ok := missingDetails(&ent.Contact{FirstName: str("A"), Email: str("a@x.co"), Phone: str("0711")}, "b@x.co", "0722", str("B"), nil); ok {
		t.Fatal("details that are there are never replaced")
	}
	if _, ok := missingDetails(&ent.Contact{FirstName: str("A")}, "p1@placeholder.local", "", nil, nil); ok {
		t.Fatal("a placeholder never fills an email")
	}
}
