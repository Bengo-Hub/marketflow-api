package contacts

import (
	"context"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Greetings by default, offers after a yes (owner, 1 January 2027). A customer gets holiday and
// birthday greetings until they turn messages off. News and offers need the person's agreement:
// Kenya's Data Protection (General) Regulations, 2021, regulation 15(4), make marketing without
// consent an offence, and regulation 14(2)(c) defines it as a message about a sale or advertising
// for one. The default is worked out here and never written on the contact, so the subscribed flags
// and consent_source keep saying only what the person really agreed to. A person who turned
// messages off stays out of both, whatever the default says.

// MarketingDefaultKey is the setting (platform row, a tenant row may override): "false" or "off"
// keeps greetings too for people who agreed.
const MarketingDefaultKey = "contacts.marketing_default_on"

// Why a contact may or may not get messages on a channel (consent_basis on the reach rows).
const (
	BasisAgreed     = "agreed"     // the person agreed and the record says how
	BasisUnrecorded = "unrecorded" // switched on, with no record of how
	BasisDefault    = "default"    // greetings only: never asked, or never answered
	BasisTurnedOff  = "turned_off"
	BasisNotAgreed  = "not_agreed" // never asked or never answered, and no greetings by default
)

// MarketingDefaultOn reads the setting; without a row greetings are on.
func MarketingDefaultOn(ctx context.Context, db *ent.Client, tenantID uuid.UUID) bool {
	switch strings.ToLower(strings.TrimSpace(svcconfig.Value(ctx, db, tenantID, MarketingDefaultKey))) {
	case "false", "off", "0", "no":
		return false
	}
	return true
}

// ChannelMarketing is what one channel may carry, and why. Whoever may get offers may be greeted.
type ChannelMarketing struct {
	Offers    bool
	Greetings bool
	Basis     string
}

// MarketingOf works out both channels of a contact; phone covers SMS and WhatsApp.
func MarketingOf(c *ent.Contact, defaultOn bool) (email, phone ChannelMarketing) {
	emailOff, phoneOff := turnedOff(c)
	of := func(flag, off bool) ChannelMarketing {
		switch {
		case off:
			return ChannelMarketing{Basis: BasisTurnedOff}
		case fromLeadForm(c) || (flag && consentRecorded(c)):
			return ChannelMarketing{Offers: true, Greetings: true, Basis: BasisAgreed}
		case flag:
			return ChannelMarketing{Offers: true, Greetings: true, Basis: BasisUnrecorded}
		case defaultOn && c.ContactType == "customer":
			return ChannelMarketing{Greetings: true, Basis: BasisDefault}
		}
		return ChannelMarketing{Basis: BasisNotAgreed}
	}
	return of(c.SubscribedEmail, emailOff), of(c.SubscribedSms, phoneOff)
}

// turnedOff reports per channel whether the person asked to be left alone: a recorded opt-out for
// the channel, or, from before opt-outs were recorded, a consent that was given and is off
// everywhere now. A channel switched on again since is not off.
func turnedOff(c *ent.Contact) (email, phone bool) {
	out, _ := c.Metadata[OptedOutKey].(map[string]any)
	src, _ := c.Metadata["consent_source"].(string)
	legacy := src != "" && src != "legacy_unverified" && src != "meta_lead_form" && !c.SubscribedEmail && !c.SubscribedSms
	return !c.SubscribedEmail && (out["email"] != nil || legacy), !c.SubscribedSms && (out["phone"] != nil || legacy)
}

// newlyOff lists the channels ("email", "phone") an update turns off: one that carries offers now
// and is switched off by staff, or every channel not already off when the person said no themselves
// (in.OptedOut). An edit form sending an "off" back unchanged turns nothing off, so a customer who
// only gets greetings keeps them.
func newlyOff(c *ent.Contact, in UpdateInput, defaultOn bool) []string {
	mail, phone := MarketingOf(c, defaultOn)
	var out []string
	for _, ch := range []struct {
		name string
		cur  ChannelMarketing
		want *bool
	}{{"email", mail, in.SubscribedEmail}, {"phone", phone, in.SubscribedSMS}} {
		if (in.OptedOut && ch.cur.Basis != BasisTurnedOff) || (ch.want != nil && !*ch.want && ch.cur.Offers) {
			out = append(out, ch.name)
		}
	}
	return out
}

// withOptOut copies meta with the opt-out recorded for these channels.
func withOptOut(meta map[string]any, channels []string, at time.Time) map[string]any {
	next := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		next[k] = v
	}
	out := map[string]any{}
	if old, ok := next[OptedOutKey].(map[string]any); ok {
		for k, v := range old {
			out[k] = v
		}
	}
	for _, ch := range channels {
		out[ch] = at.UTC().Format(time.RFC3339)
	}
	next[OptedOutKey] = out
	return next
}

// mayBeGreeted keeps contacts that may be greeted on at least one channel, as far as SQL can tell;
// MarketingOf decides per channel afterwards.
func mayBeGreeted(defaultOn bool) predicate.Contact {
	any := []predicate.Contact{
		contact.SubscribedEmail(true),
		contact.SubscribedSms(true),
		contact.LeadIDNotNil(),
		predicate.Contact(func(s *sql.Selector) {
			s.Where(sqljson.ValueEQ(contact.FieldMetadata, "meta_lead_form", sqljson.Path("consent_source")))
		}),
	}
	if defaultOn {
		any = append(any, contact.ContactType("customer"))
	}
	return contact.Or(any...)
}

// placeholderEmail is an address that reaches nobody: auth-api mints one for a phone sign-up
// (p254...@placeholder.local), and it must never stand in for the person's real address.
func placeholderEmail(v string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(v)), ".local")
}

// missingDetails is what a service that verified the person's sign-in may add to an existing
// contact: an email where there is none or only a placeholder, a phone or a name where there is
// none. It never replaces a detail that is there; changing one needs the customer's confirmation.
func missingDetails(c *ent.Contact, email, phone string, first, last *string) (UpdateInput, bool) {
	var up UpdateInput
	changed := false
	email, phone = strings.TrimSpace(email), strings.TrimSpace(phone)
	if cur := deref(c.Email); email != "" && !placeholderEmail(email) && (strings.TrimSpace(cur) == "" || placeholderEmail(cur)) {
		up.Email, changed = &email, true
	}
	if phone != "" && strings.TrimSpace(deref(c.Phone)) == "" {
		up.Phone, changed = &phone, true
	}
	if deref(c.FirstName) == "" && deref(c.LastName) == "" && first != nil && *first != "" {
		up.FirstName, up.LastName, changed = first, last, true
	}
	return up, changed
}
