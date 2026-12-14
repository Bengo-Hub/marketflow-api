package contacts

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// Consent that comes with accepting an order's terms never switches a channel back on for a
// person who opted out of it; other channels and switching off still pass.
func TestKeepOptOuts(t *testing.T) {
	on, off := true, false

	fresh := &ent.Contact{Metadata: map[string]any{}}
	if e, s := keepOptOuts(fresh, &on, &on); e == nil || s == nil {
		t.Fatal("a person who never opted out is subscribed")
	}

	phoneOut := &ent.Contact{Metadata: map[string]any{OptedOutKey: map[string]any{"phone": "2026-11-01T10:00:00Z"}}}
	e, s := keepOptOuts(phoneOut, &on, &on)
	if e == nil || !*e {
		t.Fatal("email was never opted out of: it is switched on")
	}
	if s != nil {
		t.Fatal("SMS and WhatsApp were opted out of: they stay off")
	}
	if _, s := keepOptOuts(phoneOut, nil, &off); s == nil || *s {
		t.Fatal("switching off always passes")
	}

	// From before opt-outs were recorded: consent given, then every channel switched off.
	withdrawn := &ent.Contact{Metadata: map[string]any{"consent_source": "hadia_consent"}}
	if e, s := keepOptOuts(withdrawn, &on, &on); e != nil || s != nil {
		t.Fatal("a withdrawn consent is an opt-out")
	}

	// A channel already on is left as asked.
	subscribed := &ent.Contact{SubscribedEmail: true, Metadata: map[string]any{OptedOutKey: map[string]any{"email": "x"}}}
	if e, _ := keepOptOuts(subscribed, &on, nil); e == nil {
		t.Fatal("an email already on stays as asked")
	}
}
