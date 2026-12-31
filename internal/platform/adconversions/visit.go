package adconversions

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Visits from ads (owner, 2026-12-30: "since marketflow already has access to the tenant public
// profile ... why not just automate this"). A pixel hears about the visits its ads bring from
// MarketFlow's server, so no code goes on the pages. Told is only that somebody with this ad click
// opened this page in this browser: never the network address, a name, an email or a phone, and
// nothing about a visitor who did not come from an ad.

// KeyVisits switches the reporting of visits (on, or off, the default); a tenant's row wins. It stays
// off while the published privacy and cookie policies say that Codevertex runs no advertising tracking
// and would keep it off until the visitor allows it: turn it on only with the policies changed.
const KeyVisits = "ads.report_visits"

// Click is a visit's ad click and its page.
type Click struct {
	Fbclid, Ttclid string
	Page           string // "/f/<slug>" or "/p/<slug>"
}

// consentFirst are the countries whose law wants a yes before a visit is told to an ad platform: the
// European Economic Area, the United Kingdom and Switzerland. MarketFlow's pages ask for none, so
// visits from there are not told.
var consentFirst = map[string]bool{"AT": true, "BE": true, "BG": true, "HR": true, "CY": true, "CZ": true, "DK": true, "EE": true, "FI": true,
	"FR": true, "DE": true, "GR": true, "HU": true, "IE": true, "IT": true, "LV": true, "LT": true, "LU": true, "MT": true, "NL": true, "PL": true,
	"PT": true, "RO": true, "SK": true, "SI": true, "ES": true, "SE": true, "IS": true, "LI": true, "NO": true, "GB": true, "CH": true}

// machine matches programs that open links: previews, crawlers and monitors.
var machine = regexp.MustCompile(`bot|crawl|spider|facebookexternalhit|meta-external|headless|preview|lighthouse|monitor|curl|wget|python|go-http`)

// mayTell reports whether a visit may be told: a person's browser, outside the countries that want
// consent first, that does not send Do Not Track or Global Privacy Control. Cloudflare names the
// country; a visit without one is not told.
func mayTell(h http.Header) bool {
	if h.Get("DNT") == "1" || h.Get("Sec-GPC") == "1" {
		return false
	}
	// Cubot is a phone.
	if ua := strings.ReplaceAll(strings.ToLower(h.Get("User-Agent")), "cubot", ""); ua == "" || machine.MatchString(ua) {
		return false
	}
	c := strings.ToUpper(strings.TrimSpace(h.Get("CF-IPCountry")))
	return len(c) == 2 && c != "XX" && c != "T1" && !consentFirst[c]
}

// ReportVisit reports a visit that came from an ad, once per click, to the platform whose click it is.
// It reports whether one was queued.
func ReportVisit(ctx context.Context, db *ent.Client, tenantID uuid.UUID, h http.Header, c Click) (bool, error) {
	id := c.Fbclid
	if id == "" {
		id = c.Ttclid
	}
	if db == nil || id == "" || !mayTell(h) {
		return false, nil
	}
	if !strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, tenantID, KeyVisits)), "on") {
		return false, nil
	}
	if hears, err := listens(ctx, db, tenantID, c); err != nil || !hears {
		return false, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	event := OutboxID(tenantID, "visit:"+id)
	return put(ctx, db, tenantID, tenantID, event, Event{TenantID: tenantID.String(), EventName: Visit, OccurredAt: now, SeenAt: now,
		ConversionID: event.String(), Fbclid: c.Fbclid, Ttclid: c.Ttclid, Page: c.Page, UserAgent: cut(h.Get("User-Agent"), maxUserAgent), Source: "visit"})
}

// listens reports whether the business has where the visit would go: the pixel MarketFlow sends to
// (adsetup, "MarketFlow sends your leads to Meta") or a TikTok ad account.
func listens(ctx context.Context, db *ent.Client, tenantID uuid.UUID, c Click) (bool, error) {
	if c.Fbclid != "" {
		return db.ProviderSetting.Query().Where(providersetting.TenantIDEQ(tenantID.String()), providersetting.ProviderTypeEQ("meta_ads"),
			providersetting.ProviderNameEQ("capi"), providersetting.KeyEQ("pixel_id"), providersetting.IsActiveEQ(true), providersetting.ValueNEQ("")).Exist(ctx)
	}
	return db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tenantID), connectedaccount.AccountTypeEQ("tiktok_advertiser"),
		connectedaccount.StatusEQ("active")).Exist(ctx)
}
