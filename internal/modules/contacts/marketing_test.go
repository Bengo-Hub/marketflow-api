package contacts

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// Who gets marketing with the default on and off, and why (owner, 31 December 2026).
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
		name                string
		c                   *ent.Contact
		emailOn, phoneOn    string // basis with the default on
		emailOff, phoneOff  string // basis with the default off
		wantPhoneOn, wantPh bool   // phone allowed with the default on, off
	}{
		{"never asked", &ent.Contact{ContactType: "customer"}, BasisDefault, BasisDefault, BasisNotAgreed, BasisNotAgreed, true, false},
		{"agreed", &ent.Contact{ContactType: "customer", SubscribedEmail: true, SubscribedSms: true, Metadata: meta("consent_source", "hadia_consent")},
			BasisAgreed, BasisAgreed, BasisAgreed, BasisAgreed, true, true},
		{"on with no record", &ent.Contact{ContactType: "customer", SubscribedSms: true}, BasisDefault, BasisDefault, BasisNotAgreed, BasisUnrecorded, true, true},
		{"replied STOP", &ent.Contact{ContactType: "customer", Metadata: meta(OptedOutKey, stop)}, BasisDefault, BasisTurnedOff, BasisNotAgreed, BasisTurnedOff, false, false},
		{"agreed, then off everywhere", &ent.Contact{ContactType: "customer", Metadata: meta("consent_source", "checkout_opt_in")},
			BasisTurnedOff, BasisTurnedOff, BasisTurnedOff, BasisTurnedOff, false, false},
		{"prospect never asked", &ent.Contact{ContactType: "prospect"}, BasisNotAgreed, BasisNotAgreed, BasisNotAgreed, BasisNotAgreed, false, false},
		{"lead form", &ent.Contact{ContactType: "prospect", LeadID: &lead}, BasisAgreed, BasisAgreed, BasisAgreed, BasisAgreed, true, true},
	}
	for _, tc := range cases {
		e, p := MarketingOf(tc.c, true)
		if e.Basis != tc.emailOn || p.Basis != tc.phoneOn || p.On != tc.wantPhoneOn {
			t.Errorf("%s, default on: email %+v phone %+v", tc.name, e, p)
		}
		e, p = MarketingOf(tc.c, false)
		if e.Basis != tc.emailOff || p.Basis != tc.phoneOff || p.On != tc.wantPh {
			t.Errorf("%s, default off: email %+v phone %+v", tc.name, e, p)
		}
	}
}

// Turning marketing off is recorded, whoever does it, and then the default never applies.
func TestTurningOffIsRecorded(t *testing.T) {
	off, on := false, true
	c := &ent.Contact{ContactType: "customer", Metadata: map[string]any{"source": "hadia"}}
	if got := newlyOff(c, UpdateInput{SubscribedSMS: &off}, true); len(got) != 1 || got[0] != "phone" {
		t.Fatalf("staff turned SMS and WhatsApp off: %v", got)
	}
	if got := newlyOff(c, UpdateInput{SubscribedEmail: &off, SubscribedSMS: &off}, false); len(got) != 0 {
		t.Fatalf("with the default off an unchanged form turns nothing off: %v", got)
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
		if e, p := MarketingOf(after, true); e.On || p.On {
			t.Fatal("a person who turned it off is never switched on by the default")
		}
		if after.Metadata["source"] != "hadia" || c.Metadata[OptedOutKey] != nil {
			t.Fatal("the other metadata stays, and the row read is not changed in place")
		}
		if again := newlyOff(after, UpdateInput{OptedOut: true}, true); len(again) != 0 {
			t.Fatalf("already off: %v", again)
		}
	}
}

// The edit form sends both switches back: one that is on by default is not a new consent.
func TestDropEcho(t *testing.T) {
	on, off := true, false
	def := ChannelMarketing{true, BasisDefault}
	if dropEcho(&on, def) != nil {
		t.Fatal("an untouched default switch must not be saved as consent")
	}
	if dropEcho(&off, def) == nil || dropEcho(&on, ChannelMarketing{false, BasisTurnedOff}) == nil || dropEcho(nil, def) != nil {
		t.Fatal("a real change passes")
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
