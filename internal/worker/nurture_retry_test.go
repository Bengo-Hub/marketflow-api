package worker

import (
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestNurtureSendRetryIsBounded(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	e := &ent.NurtureEnrollment{CurrentStep: 1, Metadata: map[string]any{}}
	at, ok := nurtureSendRetryAt(e, now)
	if !ok || at != now.Add(5*time.Minute) {
		t.Fatalf("first retry: %v %v", at, ok)
	}
	e.Metadata[nurtureSendRetryKey] = map[string]any{"step": float64(1), "attempts": float64(len(nurtureSendBackoff))}
	if _, ok := nurtureSendRetryAt(e, now); ok {
		t.Fatal("retries past the cap")
	}
	// The next step starts a fresh count.
	e.CurrentStep = 2
	if n := nurtureSendAttempts(e); n != 0 {
		t.Fatalf("attempts carried to the next step: %d", n)
	}
}
