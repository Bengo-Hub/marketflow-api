package tiktok

import (
	"context"
	"testing"
	"time"
)

// The Events API request (TikTok Business API SDK, PixelTrackBody, read 2026-12-25).
func TestTrackEventShape(t *testing.T) {
	f := &fakeTikTok{body: `{"code":0,"message":"OK","data":{}}`}
	c := f.client(t)
	at := time.Date(2026, 12, 25, 8, 30, 0, 0, time.FixedZone("EAT", 3*3600))
	err := c.TrackEvent(context.Background(), "tok", WebEvent{PixelCode: "C123", Event: "SubmitForm", EventID: "ev-1", At: at,
		Ttclid: "click-9", Email: "hash-e", Phone: "hash-p", URL: "https://marketflow.codevertexafrica.com/p/boi", Value: 2500, Currency: "kes"})
	if err != nil {
		t.Fatal(err)
	}
	if f.path != "/pixel/track/" || f.token != "tok" {
		t.Fatalf("request: %s %s", f.path, f.token)
	}
	p := f.payload
	if p["pixel_code"] != "C123" || p["event"] != "SubmitForm" || p["event_id"] != "ev-1" || p["timestamp"] != "2026-12-25T05:30:00Z" {
		t.Fatalf("top level: %v", p)
	}
	ctx, _ := p["context"].(map[string]any)
	ad, _ := ctx["ad"].(map[string]any)
	user, _ := ctx["user"].(map[string]any)
	page, _ := ctx["page"].(map[string]any)
	if ad["callback"] != "click-9" || user["email"] != "hash-e" || user["phone_number"] != "hash-p" || page["url"] == nil {
		t.Fatalf("context: %v", ctx)
	}
	if _, ok := user["ttp"]; ok {
		t.Fatal("an empty ttp must be left out")
	}
	props, _ := p["properties"].(map[string]any)
	if props["currency"] != "KES" || props["value"] != 2500.0 {
		t.Fatalf("properties: %v", props)
	}
}

func TestTrackEventLeavesOutEmptyParts(t *testing.T) {
	b := WebEvent{PixelCode: "C1", Event: "SubmitForm"}.Body()
	for _, k := range []string{"event_id", "timestamp", "context", "properties"} {
		if _, ok := b[k]; ok {
			t.Errorf("%s should be left out: %v", k, b)
		}
	}
	// A value without a currency means nothing to TikTok.
	if _, ok := (WebEvent{PixelCode: "C1", Event: "CompletePayment", Value: 10}).Body()["properties"]; ok {
		t.Error("properties need a currency")
	}
}

func TestChoosePixel(t *testing.T) {
	px := []Pixel{{ID: ""}, {ID: "1", Activity: "INACTIVE"}, {ID: "2", Activity: "ACTIVE", Code: "C2"}}
	if got := ChoosePixel(px); got.ID != "2" {
		t.Fatalf("active first: %v", got)
	}
	if got := ChoosePixel(px[:2]); got.ID != "1" {
		t.Fatalf("else the first with an id: %v", got)
	}
	if got := ChoosePixel(nil); got.ID != "" {
		t.Fatalf("none: %v", got)
	}
}
