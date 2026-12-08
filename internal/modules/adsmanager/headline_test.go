package adsmanager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
)

// writer is a fake marketflow-ai field writer answering status with text.
func writer(t *testing.T, status int, text string, calls *atomic.Int32) *fieldsuggest.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Field string            `json:"field"`
			Form  map[string]string `json:"form"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Field != FieldMetaHeadline || body.Form["city"] != "Kisumu" || body.Form["cta"] != "Sign up" {
			t.Errorf("writer asked %+v", body)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"text": text})
	}))
	t.Cleanup(srv.Close)
	return &fieldsuggest.Client{URL: srv.URL, Key: "k", HTTP: srv.Client(), Sleep: func(context.Context, time.Duration) {}}
}

// The review's headline tip carries the written headline to apply; a writer that fails leaves the
// tip as advice, and the launch never waits on it beyond its bound.
func TestHeadlineTipAndLaunchFallback(t *testing.T) {
	ctx := context.Background()
	city := func(context.Context, uuid.UUID) string { return "Kisumu" }
	var calls atomic.Int32
	h := &Handler{BusinessCity: city, Writer: writer(t, http.StatusOK, "Coding class for kids 6-10 in Kisumu, sign up today", &calls)}
	in := ReviewInput{Objective: "leads", AgeMin: 18, Message: "Kids 6 to 10 in Kisumu learn to code."}
	var tip *Tip
	for _, tp := range h.reviewTips(ctx, uuid.New(), in) {
		if tp.Code == "headline" {
			tip = &tp
		}
	}
	if tip == nil || tip.Apply["headline"] != "Coding class for kids 6-10 in Kisumu," && tip.Apply["headline"] != "Coding class for kids 6-10 in Kisumu" {
		t.Fatalf("headline tip: %+v", tip)
	}
	if got := h.launchHeadline(ctx, uuid.New(), uuid.Nil, BoostInput{Headline: "  Typed by me ", Objective: "leads"}); got != "Typed by me" {
		t.Fatalf("a typed headline is kept: %q", got)
	}
	if got := h.launchHeadline(ctx, uuid.New(), uuid.Nil, BoostInput{Objective: "leads", Message: "x"}); got == "" || len([]rune(got)) > HeadlineMax {
		t.Fatalf("an empty headline is written: %q", got)
	}

	var failed atomic.Int32
	h.Writer = writer(t, http.StatusBadGateway, "", &failed)
	for _, tp := range h.reviewTips(ctx, uuid.New(), in) {
		if tp.Code == "headline" && (tp.Apply != nil || tp.Message == "") {
			t.Fatalf("a failed writer still proposes: %+v", tp)
		}
	}
	if got := h.launchHeadline(ctx, uuid.New(), uuid.Nil, BoostInput{Objective: "leads"}); got != "" {
		t.Fatalf("no brief and no writer leaves the headline empty: %q", got)
	}
	if failed.Load() != 6 {
		t.Fatalf("each ask is bounded to the writer's 3 tries, got %d calls for 2 asks", failed.Load())
	}
}

func TestClipHeadline(t *testing.T) {
	if got := clipHeadline("  Tech Explorers:\n an 8-week coding class for ages 6 to 10 in Kisumu "); len([]rune(got)) > HeadlineMax || got != "Tech Explorers: an 8-week coding class" {
		t.Fatalf("clipped to %q", got)
	}
	if got := clipHeadline("Short one"); got != "Short one" {
		t.Fatalf("a short headline changed: %q", got)
	}
}
