package worker

import (
	"testing"
	"time"
)

// Dates inside 30 or 7 days are due at their smallest step; past, far or unreadable ones are not.
func TestDueShutdowns(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	got := dueShutdowns(map[string]any{
		"gpt-old":     "2026-12-05", // 4 days: step 7
		"claude-old":  "2026-12-20", // 19 days: step 30
		"far":         "2027-06-01",
		"gone":        "2026-11-01",
		"bad":         "next week",
		"not-string":  42,
		"":            "2026-12-02",
		"today-model": "2026-12-01", // 0 days: step 7
	}, now)
	if len(got) != 3 || got[0].Model != "today-model" || got[0].Step != 7 || got[1].Model != "gpt-old" || got[1].Step != 7 || got[2].Model != "claude-old" || got[2].Step != 30 {
		t.Fatalf("due = %+v", got)
	}
}
