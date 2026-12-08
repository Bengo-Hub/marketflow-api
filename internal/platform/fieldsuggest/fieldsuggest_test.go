package fieldsuggest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSuggestRetriesThenGivesUp(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-API-Key") != "k" || r.URL.Path != Path {
			t.Errorf("key %q path %q", r.Header.Get("X-API-Key"), r.URL.Path)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	var waits []time.Duration
	c := &Client{URL: srv.URL, Key: "k", HTTP: srv.Client(), Sleep: func(_ context.Context, d time.Duration) { waits = append(waits, d) }}
	if _, err := c.Suggest(context.Background(), uuid.New(), "presence_bio_short", nil); err == nil {
		t.Fatal("a failing writer gave no error")
	}
	if calls.Load() != attempts || len(waits) != attempts-1 {
		t.Fatalf("calls %d waits %v, want %d calls", calls.Load(), waits, attempts)
	}
	if waits[0] < time.Second || waits[0] > time.Second+time.Second/4 || waits[1] < 2*time.Second {
		t.Fatalf("waits are not 1 s and 2 s with jitter: %v", waits)
	}
}

func TestSuggestRefusalIsFinal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		_, _ = w.Write([]byte(`{"text":"never read"}`))
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, HTTP: srv.Client(), Sleep: func(context.Context, time.Duration) {}}
	if _, err := c.Suggest(context.Background(), uuid.New(), "presence_bio_long", nil); err == nil || calls.Load() != 1 {
		t.Fatalf("a blocked text was tried again: calls %d err %v", calls.Load(), err)
	}
}

func TestSuggestText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"field":"presence_bio_short","text":"Fresh bread for Busia"}`))
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, HTTP: srv.Client()}
	got, err := c.Suggest(context.Background(), uuid.New(), "presence_bio_short", map[string]string{"name": "Loaf"})
	if err != nil || got.Text != "Fresh bread for Busia" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := (&Client{}).Suggest(context.Background(), uuid.New(), "x", nil); err != ErrOff {
		t.Fatalf("an unconfigured writer: %v", err)
	}
}
