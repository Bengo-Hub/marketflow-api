package tiktok

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// Server side web events (TikTok's Events API, POST /pixel/track/; TikTok Business API SDK,
// EventCallbackApi and PixelTrackBody, read 2026-12-25). MarketFlow reports a lead from a TikTok
// ad to the ad account's pixel, the way it reports to Meta's Conversions API, so TikTok counts a
// form sent even when the page's browser pixel was blocked. The call takes the same access token
// as the rest of the Marketing API.

// WebEvent is one event for a pixel. Email, Phone and ExternalID must already be SHA-256 hashed.
type WebEvent struct {
	PixelCode string
	// Event is a TikTok standard event name, for example Lead or Purchase.
	Event string
	// EventID lets TikTok count an event once when the browser pixel sends it too.
	EventID string
	At      time.Time
	// Ttclid is the click id TikTok adds to the landing page link; Ttp is the browser pixel's
	// _ttp cookie when the page had one.
	Ttclid, Ttp              string
	Email, Phone, ExternalID string
	// URL is the page the event happened on and UserAgent the browser it happened in.
	URL, UserAgent string
	Value          float64
	Currency       string
}

// Body is the /pixel/track/ request. Empty parts are left out.
func (e WebEvent) Body() map[string]any {
	b := map[string]any{"pixel_code": e.PixelCode, "event": e.Event}
	if e.EventID != "" {
		b["event_id"] = e.EventID
	}
	if !e.At.IsZero() {
		b["timestamp"] = e.At.UTC().Format(time.RFC3339)
	}
	ctx := map[string]any{}
	if e.Ttclid != "" {
		ctx["ad"] = map[string]any{"callback": e.Ttclid}
	}
	if e.URL != "" {
		ctx["page"] = map[string]any{"url": e.URL}
	}
	if e.UserAgent != "" {
		ctx["user_agent"] = e.UserAgent
	}
	user := map[string]any{}
	for k, v := range map[string]string{"email": e.Email, "phone_number": e.Phone, "external_id": e.ExternalID, "ttp": e.Ttp} {
		if v != "" {
			user[k] = v
		}
	}
	if len(user) > 0 {
		ctx["user"] = user
	}
	if len(ctx) > 0 {
		b["context"] = ctx
	}
	if e.Value > 0 && e.Currency != "" {
		b["properties"] = map[string]any{"value": e.Value, "currency": strings.ToUpper(e.Currency)}
	}
	return b
}

// TrackEvent sends one web event to the pixel.
func (c *Client) TrackEvent(ctx context.Context, token string, e WebEvent) error {
	return c.call(ctx, http.MethodPost, "/pixel/track/", token, nil, e.Body(), nil)
}

// ChoosePixel is the pixel MarketFlow uses on an ad account: the first active one, else the
// first listed; the zero Pixel when there is none.
func ChoosePixel(px []Pixel) Pixel {
	for _, p := range px {
		if p.ID != "" && p.Activity == "ACTIVE" {
			return p
		}
	}
	for _, p := range px {
		if p.ID != "" {
			return p
		}
	}
	return Pixel{}
}
