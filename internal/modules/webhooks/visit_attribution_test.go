package webhooks

import (
	"strings"
	"testing"
)

// /p page events keep the visit's utm_* tags and click ids, trimmed and capped; a non-text or
// empty value under those keys is dropped and other keys stay as sent (plan E3, 2026-11-29).
func TestCleanEventMetadata(t *testing.T) {
	got := cleanEventMetadata(map[string]any{
		"utm_source": " tiktok ", "utm_campaign": strings.Repeat("c", 400), "utm_medium": "", "gclid": 5, "offering": "Aloe gel",
	})
	if got["utm_source"] != "tiktok" || len(got["utm_campaign"].(string)) != maxAttributionLen || got["offering"] != "Aloe gel" {
		t.Fatalf("kept %v", got)
	}
	if _, ok := got["utm_medium"]; ok {
		t.Error("empty value kept")
	}
	if _, ok := got["gclid"]; ok {
		t.Error("non-text value kept")
	}
	if cleanEventMetadata(nil) != nil {
		t.Error("nil stays nil")
	}
	// A click id is kept whole or not at all: cut short it matches no click.
	got = cleanEventMetadata(map[string]any{"ttclid": strings.Repeat("t", 600), "fbclid": strings.Repeat("f", maxClickIDLen+1)})
	if _, ok := got["fbclid"]; ok || len(got["ttclid"].(string)) != 600 {
		t.Errorf("click ids: %v", got)
	}
}

// A booking made on a tagged page keeps the tags on its lead like a funnel lead.
func TestBookingLeadKeepsAttribution(t *testing.T) {
	in := publicBookingInput{bookingAttribution: bookingAttribution{UTMSource: "instagram", UTMMedium: "social", UTMCampaign: "ad-1234", TTCLID: "tt-1"}}
	got := bookingLead([16]byte{1}, in, "a@b.example", "Ann", map[string]any{"captured_via": "booking_widget"})
	if got.UTMSource == nil || *got.UTMSource != "instagram" || got.UTMMedium == nil || *got.UTMCampaign != "ad-1234" {
		t.Fatalf("utm columns %+v", got)
	}
	if got.Metadata["ttclid"] != "tt-1" || got.Metadata["captured_via"] != "booking_widget" || got.Source != "booking" {
		t.Fatalf("metadata %v", got.Metadata)
	}
	none := bookingLead([16]byte{1}, publicBookingInput{}, "a@b.example", "Ann", map[string]any{})
	if none.UTMSource != nil || none.UTMMedium != nil || none.UTMCampaign != nil {
		t.Fatal("no tags, no columns")
	}
}
