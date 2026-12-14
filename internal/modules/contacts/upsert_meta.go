package contacts

import (
	"fmt"
	"regexp"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// keepOptOuts drops a service's request to switch a channel on when the person opted out of it:
// a recorded opt-out for that channel (metadata opted_out, "email" or "phone"; the phone one
// covers SMS and WhatsApp), or, from before opt-outs were recorded, a consent that was given and
// later switched off everywhere (the same rule as OptedOut, applied to both channels). An opt-out
// of one channel leaves the other free. Switching a channel off always passes. A channel already
// on stays as asked.
func keepOptOuts(c *ent.Contact, email, sms *bool) (*bool, *bool) {
	if c == nil {
		return email, sms
	}
	out, _ := c.Metadata[OptedOutKey].(map[string]any)
	src, _ := c.Metadata["consent_source"].(string)
	legacy := src != "" && src != "legacy_unverified" && src != "meta_lead_form" && !c.SubscribedEmail && !c.SubscribedSms
	if email != nil && *email && !c.SubscribedEmail && (out["email"] != nil || legacy) {
		email = nil
	}
	if sms != nil && *sms && !c.SubscribedSms && (out["phone"] != nil || legacy) {
		sms = nil
	}
	return email, sms
}

// What a calling service may attach to a contact through POST /internal/contacts/upsert: its
// own ids and labels (Hadia sends source "hadia" and hadia_owner_id), never free-form data.
const (
	upsertMetaMaxKeys = 10
	upsertMetaMaxLen  = 200
)

var upsertMetaKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

// upsertReserved are metadata keys other parts of the CRM own (consent, plan limits); a caller
// cannot set them through the upsert.
var upsertReserved = map[string]bool{"consent_source": true, "consent_at": true, MetaOverLimit: true}

// upsertMeta checks the caller's metadata and adds source. It returns a message for a 400 when
// a key or value is not allowed.
func upsertMeta(source string, meta map[string]any) (map[string]any, string) {
	if len(meta) > upsertMetaMaxKeys {
		return nil, fmt.Sprintf("at most %d metadata keys", upsertMetaMaxKeys)
	}
	out := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		s, ok := v.(string)
		if !upsertMetaKey.MatchString(k) || upsertReserved[k] || k == "source" {
			return nil, fmt.Sprintf("metadata key %q is not allowed", k)
		}
		if !ok || len(s) > upsertMetaMaxLen {
			return nil, fmt.Sprintf("metadata %q must be text of at most %d characters", k, upsertMetaMaxLen)
		}
		out[k] = s
	}
	if source != "" {
		if !upsertMetaKey.MatchString(source) {
			return nil, "source must be a short lower-case name"
		}
		out["source"] = source
	}
	return out, ""
}

// applyServiceConsent records a calling service's marketing choice in the contact's metadata.
// Turning a channel on writes consent_source "<source>_consent" and consent_at (the broadcast
// engine treats that as recorded consent, KDPA s.37); turning every channel off drops them.
// changed is false when the flags already match.
func applyServiceConsent(meta map[string]any, curEmail, curSMS bool, email, sms *bool, source string, at time.Time) (map[string]any, bool) {
	nextEmail, nextSMS := curEmail, curSMS
	if email != nil {
		nextEmail = *email
	}
	if sms != nil {
		nextSMS = *sms
	}
	if nextEmail == curEmail && nextSMS == curSMS {
		return meta, false
	}
	out := make(map[string]any, len(meta)+2)
	for k, v := range meta {
		out[k] = v
	}
	switch {
	case (nextEmail && !curEmail) || (nextSMS && !curSMS):
		out["consent_source"] = source + "_consent"
		out["consent_at"] = at.Format(time.RFC3339)
	case !nextEmail && !nextSMS:
		delete(out, "consent_source")
		delete(out, "consent_at")
	}
	return out, true
}

// mergeUpsertMeta adds patch to an existing contact's metadata. source is only set when the
// contact has none. changed is false when nothing would change, so no write is made.
func mergeUpsertMeta(current, patch map[string]any) (map[string]any, bool) {
	if len(patch) == 0 {
		return current, false
	}
	out := make(map[string]any, len(current)+len(patch))
	for k, v := range current {
		out[k] = v
	}
	changed := false
	for k, v := range patch {
		if k == "source" {
			if s, _ := current["source"].(string); s != "" {
				continue
			}
		}
		if cur, ok := current[k]; !ok || cur != v {
			out[k] = v
			changed = true
		}
	}
	return out, changed
}
