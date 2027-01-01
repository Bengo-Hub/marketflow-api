package tenant

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/bengobox/marketflow-api/internal/platform/assistant"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// Business types. "flp" switches on the Forever Living sections, links and compliance rules.
const (
	BusinessTypeFLP     = "flp"
	BusinessTypeGeneric = "generic"
)

// PublicMetadataKeys are the Tenant.metadata keys the public /p/{slug} page may show.
// Everything else in metadata is private (the Marketing OS brand context, switches,
// anything a later sprint adds) and must never leave through a public route.
var PublicMetadataKeys = []string{
	"tagline",
	"bio",
	"story",
	"video_url",
	"logo_url",
	"cover_url",
	"opportunity_text",
	"socials",
	"offerings",
	"booking_enabled",
	"brand_primary_color",
	"contact_email",
}

// ReservedMetadataKeys belong to other features and are written only through their own
// endpoints. The profile PATCH ignores them, so a profile form that sends the whole
// metadata object back cannot overwrite a newer brand context.
var ReservedMetadataKeys = []string{
	marketingos.MetadataKey,
	marketingos.DailyBriefKey,
	marketingos.ChatSummariesKey,
	// Written by the profile PATCH only when a business type is saved.
	marketingos.BusinessTypeChosenKey,
	OnboardingMetadataKey,
	// The brand image list holds storage keys; only its own endpoints may write it.
	brandimages.MetadataKey,
	// The website import's last run and the files whose delete is being retried.
	brandimages.ImportMarkerKey,
	brandimages.OrphanKey,
	// Brand face consents and the opt-in, written only by /tenant/brand-faces (admins).
	brandimages.FacesKey,
	brandimages.FacesOnKey,
	// A pharmacy's PPB advert approval references, written only by PUT /creative/ppb-approvals
	// (creative.PPBApprovalsMetadataKey; owner, 2026-11-14).
	PPBApprovalsMetadataKey,
	// Which ad account ads run on, written only by PUT /ads/ad-accounts/{id}.
	adaccounts.TenantKey,
	// The contact enricher switches and the clear they queue, written only by PUT
	// /tenant/os-settings, so switching off always queues the removal of the stored profiles.
	marketingos.ContactEnrichmentKey,
	marketingos.ContactEnrichmentWebKey,
	marketingos.ContactEnrichmentClearKey,
	// The tenant's Meta Page is set only by the Meta connect flow (tenants.meta_page_id); a member
	// must not claim a rival's Page here and receive its leads (OWASP review 2026-11-18).
	"meta_page_id",
	// The account's logo and colour, mirrored by the tenant syncer only.
	shareddefaults.AccountKey,
	// The learning loop's results (Sprint 20 #78), written only by the worker.
	learning.ResultsKey,
}

// PPBApprovalsMetadataKey mirrors creative.PPBApprovalsMetadataKey (this package may not import
// creative); a creative test checks the two agree and that the key is reserved.
const PPBApprovalsMetadataKey = "ppb_approvals"

// OnboardingMetadataKey holds the setup checklist state ({dismissed_at, completed_at}),
// written only by the onboarding endpoints.
const OnboardingMetadataKey = "onboarding"

// PublicMetadata returns only the allow-listed keys of a tenant's metadata.
func PublicMetadata(meta map[string]any) map[string]any {
	out := make(map[string]any, len(PublicMetadataKeys))
	for _, k := range PublicMetadataKeys {
		if v, ok := meta[k]; ok {
			out[k] = v
		}
	}
	return out
}

// ProfileMetadataPatch is the part of a profile update that may be written: the sent keys
// minus the reserved ones. It is merged in the database (metastore.SetKeys), so a profile
// form that sends the whole metadata object back can neither overwrite a newer brand context
// nor drop keys another writer saved meanwhile. A null value removes the key.
func ProfileMetadataPatch(update map[string]any) map[string]any {
	out := make(map[string]any, len(update))
	for k, v := range update {
		if isReserved(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func isReserved(key string) bool {
	for _, r := range ReservedMetadataKeys {
		if key == r {
			return true
		}
	}
	return false
}

// Offering limits keep the public page fast and the metadata row small.
const (
	maxOfferings        = 24
	maxOfferingNameLen  = 80
	maxOfferingDescLen  = 280
	maxOfferingURLLen   = 1000
	maxOfferingLabelLen = 40
	maxOfferingCodeLen  = 12
)

// ValidateOfferings checks metadata.offerings: a list of objects with a name and
// optional description, image_url, url, price_label, flp_item_code and cc.
func ValidateOfferings(v any) error {
	if v == nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		return fmt.Errorf("offerings must be a list")
	}
	if len(list) > maxOfferings {
		return fmt.Errorf("at most %d offerings", maxOfferings)
	}
	for i, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("offering %d must be an object", i+1)
		}
		name, _ := item["name"].(string)
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("offering %d needs a name", i+1)
		}
		if err := maxLen(item, "name", maxOfferingNameLen, i); err != nil {
			return err
		}
		if err := maxLen(item, "description", maxOfferingDescLen, i); err != nil {
			return err
		}
		if err := maxLen(item, "price_label", maxOfferingLabelLen, i); err != nil {
			return err
		}
		if err := maxLen(item, "flp_item_code", maxOfferingCodeLen, i); err != nil {
			return err
		}
		for _, k := range []string{"url", "image_url"} {
			s, _ := item[k].(string)
			if s == "" {
				continue
			}
			if len(s) > maxOfferingURLLen || !safeURL(s) {
				return fmt.Errorf("offering %d has an invalid %s", i+1, k)
			}
		}
	}
	return nil
}

func maxLen(item map[string]any, key string, limit, i int) error {
	if s, ok := item[key].(string); ok && len([]rune(s)) > limit {
		return fmt.Errorf("offering %d %s is longer than %d characters", i+1, key, limit)
	}
	return nil
}

// safeURL accepts http(s) URLs and site-relative paths ("/images/..."), never
// javascript: or data: URLs.
func safeURL(s string) bool {
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// Business address limits (profile metadata business_address and business_city, owner
// 2026-11-20): the ads place their scenes in the business's own town and the chat states it.
// brand_say is how the business name is said aloud (creative.BrandSayKey, owner 2026-12-24),
// as short as the voice prompt carries.
const (
	maxBusinessAddressLen = 200
	maxBusinessCityLen    = 80
	maxBrandSayLen        = 60
)

// ValidateBusinessAddress checks the profile's private text fields (the address and how the
// name is said): strings within their limits.
func ValidateBusinessAddress(meta map[string]any) error {
	for key, limit := range map[string]int{"business_address": maxBusinessAddressLen, "business_city": maxBusinessCityLen, "brand_say": maxBrandSayLen} {
		v, ok := meta[key]
		if !ok || v == nil {
			continue
		}
		s, isStr := v.(string)
		if !isStr {
			return fmt.Errorf("%s must be text", key)
		}
		if len([]rune(strings.TrimSpace(s))) > limit {
			return fmt.Errorf("%s is limited to %d characters", key, limit)
		}
	}
	// The name the chat assistant goes by; empty goes back to the one worked out from the business.
	if v := meta[assistant.MetaKey]; v != nil && v != "" && assistant.Chosen(v) == "" {
		return errors.New("the name in your chat can be letters only, up to 40 of them")
	}
	return nil
}
