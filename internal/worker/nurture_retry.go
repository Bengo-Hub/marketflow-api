package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A nurture step whose send failed is tried again with backoff before an optional step is
// skipped (2026-11-29: a wrong notifications route made every optional step skip at once, so no
// lead follow-up ever left and nothing showed it). The count lives in the enrolment's metadata,
// keyed by step, so moving to the next step starts a fresh count.

// nurtureSendRetryKey is the enrolment metadata key {"step": n, "attempts": k}.
const nurtureSendRetryKey = "send_retry"

// nurtureSendBackoff is the wait before each retry; its length is the retry cap.
var nurtureSendBackoff = []time.Duration{5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

// nurtureSendRetryAt returns when to try the current step again, or false once the retries for
// this step are used.
func nurtureSendRetryAt(e *ent.NurtureEnrollment, now time.Time) (time.Time, bool) {
	n := nurtureSendAttempts(e)
	if n >= len(nurtureSendBackoff) {
		return time.Time{}, false
	}
	return now.Add(nurtureSendBackoff[n]), true
}

// nurtureSendAttempts is how many retries the current step has had.
func nurtureSendAttempts(e *ent.NurtureEnrollment) int {
	m, _ := e.Metadata[nurtureSendRetryKey].(map[string]any)
	if m == nil {
		return 0
	}
	if step, _ := m["step"].(float64); int(step) != e.CurrentStep {
		return 0
	}
	n, _ := m["attempts"].(float64)
	return int(n)
}

// scheduleSendRetry counts one more retry of the current step and sets when it runs.
func (h *NurtureStepHandler) scheduleSendRetry(ctx context.Context, e *ent.NurtureEnrollment, at time.Time) error {
	meta := map[string]any{}
	for k, v := range e.Metadata {
		meta[k] = v
	}
	meta[nurtureSendRetryKey] = map[string]any{"step": float64(e.CurrentStep), "attempts": float64(nurtureSendAttempts(e) + 1)}
	if _, err := h.db.NurtureEnrollment.UpdateOneID(e.ID).SetMetadata(meta).SetNextStepAt(at).Save(ctx); err != nil {
		return fmt.Errorf("schedule nurture retry: %w", err)
	}
	return nil
}

// truncateErr is an error's text, short enough for a timeline note.
func truncateErr(err error) string {
	if err == nil {
		return ""
	}
	return truncate(err.Error(), 200)
}
