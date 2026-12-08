package creative

import (
	"context"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Where a paid ad sends people (owner, 2026-11-30): every campaign MarketFlow makes (Run ads on
// Google, Meta and TikTok, boosts) takes its destination from the ad itself, through this one
// helper so all platforms agree:
//   - funnel (default): the ad's own lead page, made for its topic (a Forever distributor's /p
//     page), with UTM tags; a business without one gets its booking page;
//   - booking: the business's booking page (/book/{slug}); an ad whose goal is booking a call
//     always goes there;
//   - website: the business's own website, with UTM tags.
// A tenant row of ads.destination overrides the platform row. On Google the booking page is also
// added as a "Book a call" sitelink while ads.booking_sitelink is on (default).

// Config keys.
const (
	KeyAdsDestination  = "ads.destination"      // funnel (default) | booking | website
	KeyBookingSitelink = "ads.booking_sitelink" // on (default) | off
)

// Destinations.
const (
	DestFunnel  = "funnel"
	DestBooking = "booking"
	DestWebsite = "website"
)

// Destination is the tenant's ads.destination, funnel when unset or unknown.
func Destination(ctx context.Context, db *ent.Client, t *ent.Tenant) string {
	if db == nil || t == nil {
		return DestFunnel
	}
	switch v := strings.ToLower(strings.TrimSpace(svcconfig.Value(ctx, db, t.ID, KeyAdsDestination))); v {
	case DestBooking, DestWebsite:
		return v
	}
	return DestFunnel
}

// BookingSitelinkOn reports ads.booking_sitelink (on unless set to off).
func BookingSitelinkOn(ctx context.Context, db *ent.Client, t *ent.Tenant) bool {
	if db == nil || t == nil {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, t.ID, KeyBookingSitelink)), "off")
}

// bookingGoal reports an ad made to get calls booked.
func bookingGoal(b *ent.CreativeBrief) bool {
	switch strings.ToLower(strings.TrimSpace(b.Objective)) {
	case "booking", "bookings", "meetings", "book_call":
		return true
	}
	g, _ := b.Metadata["goal"].(string)
	return strings.EqualFold(strings.TrimSpace(g), "booking")
}

// bookingOpen reports a business whose booking page is on (not switched off in its profile).
func bookingOpen(t *ent.Tenant) bool {
	if t == nil || t.Slug == "" {
		return false
	}
	on, set := t.Metadata["booking_enabled"].(bool)
	return !set || on
}

// tenantWebsite is the business's own https website, "" without one.
func tenantWebsite(t *ent.Tenant) string {
	for _, k := range []string{"website", "website_url"} {
		if s, _ := t.Metadata[k].(string); strings.HasPrefix(strings.TrimSpace(s), "https://") {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// pickDestination chooses the paid ad's link from the candidates, by the tenant's setting and the
// ad's goal; funnel is the ad's lead page ("" without one).
func pickDestination(mode string, goalBooking bool, funnel, booking, website string) string {
	if goalBooking && booking != "" {
		return booking
	}
	switch mode {
	case DestBooking:
		if booking != "" {
			return booking
		}
	case DestWebsite:
		if website != "" {
			return website
		}
	}
	if funnel != "" {
		return funnel
	}
	return booking // no lead page: the booking page, else "" (callers fall back to the website)
}

// paidLanding is where a paid ad sends people (see the top of this file).
func (k *PostKit) paidLanding(ctx context.Context, b *ent.CreativeBrief, source string) string {
	t, err := k.Svc.db.Tenant.Get(ctx, b.TenantID)
	if err != nil {
		return k.funnelLanding(ctx, b, source, "paid")
	}
	booking := ""
	if bookingOpen(t) {
		booking = postcaption.BookingURL(k.Base, t.Slug, b.ID.String(), source, "paid")
	}
	return pickDestination(Destination(ctx, k.Svc.db, t), bookingGoal(b),
		k.funnelLanding(ctx, b, source, "paid"), booking, postcaption.Tag(tenantWebsite(t), b.ID.String(), source, "paid"))
}

// BookingLink is the business's booking page tagged for a paid ad on a platform, "" when its
// booking page is off or ads.booking_sitelink is off (the Google sitelink).
func (k *PostKit) BookingLink(ctx context.Context, v *ent.CreativeVersion, source string) string {
	t, err := k.Svc.db.Tenant.Get(ctx, v.TenantID)
	if err != nil || !bookingOpen(t) || !BookingSitelinkOn(ctx, k.Svc.db, t) {
		return ""
	}
	return postcaption.BookingURL(k.Base, t.Slug, v.BriefID.String(), source, "paid")
}

// BookingOpen reports a business whose booking page is on (not switched off in its profile).
func BookingOpen(t *ent.Tenant) bool { return bookingOpen(t) }
