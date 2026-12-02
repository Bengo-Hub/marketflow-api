package tenant

import (
	"context"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

// Sign-up defaults (owner, 2026-12-02). A new business's public profile is never left blank for
// what the sign-up already told us: the contact email is the email it signed up with, the WhatsApp
// number is the number it signed up with, and a Forever business's website is its own /p page.
// Only empty values are filled, so the business changes any of them later and keeps its change.

// signupWhatsApp is the first usable phone from the sign-up: the owner's, the account's contact
// phone, then the numbers the sign-up form put in the account metadata.
func signupWhatsApp(remote *authTenant) string {
	if remote == nil {
		return ""
	}
	cands := []string{remote.ContactPhone}
	if remote.Owner != nil {
		cands = append([]string{remote.Owner.Phone}, cands...)
	}
	for _, k := range []string{"whatsapp_number", "contact_phone", "phone"} {
		if v, ok := remote.Metadata[k].(string); ok {
			cands = append(cands, v)
		}
	}
	for _, c := range cands {
		if strings.TrimSpace(c) == "" {
			continue
		}
		if clean, err := CleanPhone(c); err == nil && clean != "" {
			return clean
		}
	}
	return ""
}

// signupContactEmail is the account's contact email, else the owner's sign-up email.
func signupContactEmail(remote *authTenant) string {
	if remote == nil {
		return ""
	}
	if e := strings.TrimSpace(remote.ContactEmail); e != "" {
		return e
	}
	if remote.Owner != nil {
		return strings.TrimSpace(remote.Owner.Email)
	}
	if e, ok := remote.Metadata["contact_email"].(string); ok {
		return strings.TrimSpace(e)
	}
	return ""
}

// fillSignupDefaults fills an existing tenant's empty contact email, website (Forever) and WhatsApp
// number from the sign-up details. Only the keys that change are written (metastore.SetKeys), so a
// concurrent profile edit is never overwritten; best effort, logged.
func (s *Syncer) fillSignupDefaults(ctx context.Context, id uuid.UUID, remote *authTenant) {
	t, err := s.client.Tenant.Get(ctx, id)
	if err != nil {
		return
	}
	isFLP := t.BusinessType == BusinessTypeFLP
	filled := withSignupDefaults(t.Metadata, remote, t.Slug, isFLP)
	keys := map[string]any{}
	for _, k := range []string{"contact_email", "socials"} {
		if !reflect.DeepEqual(filled[k], t.Metadata[k]) && filled[k] != nil {
			keys[k] = filled[k]
		}
	}
	if len(keys) > 0 {
		if err := metastore.SetKeys(ctx, s.client, id, keys); err != nil {
			s.logger.Warn("sign-up defaults not saved", zap.String("tenant", id.String()), zap.Error(err))
		}
	}
	if t.WhatsappNumber == nil || *t.WhatsappNumber == "" {
		if wa := signupWhatsApp(remote); wa != "" {
			if _, err := s.client.Tenant.Update().Where(enttenant.ID(id), enttenant.Or(enttenant.WhatsappNumberIsNil(), enttenant.WhatsappNumberEQ(""))).
				SetWhatsappNumber(wa).Save(ctx); err != nil {
				s.logger.Warn("sign-up WhatsApp not saved", zap.String("tenant", id.String()), zap.Error(err))
			}
		}
	}
}

// withSignupDefaults returns meta with the empty contact email and, for a Forever business, the
// empty website filled. meta itself is not changed.
func withSignupDefaults(meta map[string]any, remote *authTenant, slug string, isFLP bool) map[string]any {
	out := make(map[string]any, len(meta)+2)
	for k, v := range meta {
		out[k] = v
	}
	if cur, _ := out["contact_email"].(string); strings.TrimSpace(cur) == "" {
		if e := signupContactEmail(remote); e != "" {
			out["contact_email"] = e
		}
	}
	if isFLP && slug != "" {
		socials := map[string]any{}
		if s, ok := out["socials"].(map[string]any); ok {
			for k, v := range s {
				socials[k] = v
			}
		}
		if w, _ := socials["website"].(string); strings.TrimSpace(w) == "" {
			socials["website"] = (&flp.LinkBuilder{TenantSlug: slug}).ProfileURL()
			out["socials"] = socials
		}
	}
	return out
}
