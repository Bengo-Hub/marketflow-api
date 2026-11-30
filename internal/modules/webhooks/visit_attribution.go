package webhooks

import "strings"

// Visits to a business's /p page keep where they came from (plan E3, 2026-11-29): Forever
// distributors' ads and every post's short link land there with utm_* tags, so the page view,
// its clicks and a booking made on it carry them the way a funnel lead does.

// attributionKeys are the UTM tags and ad click ids kept from a visit.
var attributionKeys = []string{"utm_source", "utm_medium", "utm_campaign", "utm_content", "utm_term",
	"fbclid", "gclid", "wbraid", "gbraid", "ttclid"}

// maxAttributionLen caps each kept value (the endpoints are public).
const maxAttributionLen = 256

func capAttribution(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > maxAttributionLen {
		v = v[:maxAttributionLen]
	}
	return v
}

// cleanEventMetadata is a profile event's metadata with its attribution values trimmed and capped:
// a non-text or empty value under an attribution key is dropped, other keys are kept as sent.
func cleanEventMetadata(meta map[string]any) map[string]any {
	if meta == nil {
		return nil
	}
	for _, k := range attributionKeys {
		raw, ok := meta[k]
		if !ok {
			continue
		}
		s, _ := raw.(string)
		if s = capAttribution(s); s == "" {
			delete(meta, k)
			continue
		}
		meta[k] = s
	}
	return meta
}

// bookingAttribution is what a booking made on a page tagged with utm_* passes on.
type bookingAttribution struct {
	UTMSource   string `json:"utm_source"`
	UTMMedium   string `json:"utm_medium"`
	UTMCampaign string `json:"utm_campaign"`
	UTMContent  string `json:"utm_content"`
	UTMTerm     string `json:"utm_term"`
	FBCLID      string `json:"fbclid"`
	GCLID       string `json:"gclid"`
	WBRAID      string `json:"wbraid"`
	GBRAID      string `json:"gbraid"`
	TTCLID      string `json:"ttclid"`
}

// leadFields are the lead's utm columns ("" left nil) and the rest for its metadata, the same
// split a funnel lead gets (PublicCreateLead).
func (a bookingAttribution) leadFields() (source, medium, campaign *string, meta map[string]any) {
	ptr := func(v string) *string {
		if v = capAttribution(v); v == "" {
			return nil
		}
		return &v
	}
	meta = attributionMetadata(publicLeadInput{UTMContent: a.UTMContent, UTMTerm: a.UTMTerm, FBCLID: a.FBCLID,
		GCLID: a.GCLID, WBRAID: a.WBRAID, GBRAID: a.GBRAID, TTCLID: a.TTCLID})
	return ptr(a.UTMSource), ptr(a.UTMMedium), ptr(a.UTMCampaign), meta
}
