package adconversions

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// KeyTikTokEvents maps MarketFlow's conversion names to TikTok standard web events, a JSON object
// such as {"NewLead":"Lead"}. The platform row is the default and a tenant row replaces names
// for that business; a name mapped to "" is not sent to TikTok.
const KeyTikTokEvents = "ads.tiktok.events"

// tiktokEvents are the defaults, from TikTok's standard events (help page "About Standard Events
// in TikTok Ads Manager", read 2026-12-25): a person who leaves their details is a Lead, a
// qualified lead completed a registration with the business, a meeting is a Schedule and a sale a
// Purchase. TikTok renamed SubmitForm to Lead and CompletePayment to Purchase ("How to Adopt
// TikTok's Updated Standard Events", read 2026-12-26); it still converts the old names, but a new
// pixel should use the new ones, and an event's history does not carry over to its new name.
var tiktokEvents = map[string]string{
	NewLead:  "Lead",
	Lead:     "CompleteRegistration",
	Booking:  "Schedule",
	Purchase: "Purchase",
	Visit:    "ViewContent", // "when a visitor views a specific page" (same page, read 2026-12-31)
}

// TikTokEventName is the TikTok event for one of MarketFlow's conversion names under the given
// settings (nil keeps the defaults); "" means it is not sent.
func TikTokEventName(settings map[string]any, name string) string {
	if v, ok := settings[name]; ok {
		s, _ := v.(string)
		return strings.TrimSpace(s)
	}
	return tiktokEvents[name]
}

// TikTokEvent reads the business's mapping and names the TikTok event for a conversion.
func TikTokEvent(ctx context.Context, db *ent.Client, tenantID uuid.UUID, name string) string {
	return TikTokEventName(svcconfig.Object(ctx, db, tenantID, KeyTikTokEvents), name)
}

// FromTikTok reports whether a conversion belongs to TikTok: the lead carries TikTok's click id or
// came in from a TikTok ad. A lead from another platform's ad is never sent to TikTok, so TikTok
// does not take credit for it.
func FromTikTok(ev Event) bool {
	return ev.Ttclid != "" || ev.LeadSource == "tiktok_ad"
}
