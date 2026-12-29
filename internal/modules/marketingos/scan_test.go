package marketingos

import (
	"encoding/json"
	"strings"
	"testing"
)

func scanMeta(t *testing.T, s string) map[string]any {
	t.Helper()
	var meta map[string]any
	if err := json.Unmarshal([]byte(s), &meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

// The best winners lead whatever competitor they belong to, unrelated ones and repeats are out, and
// a competitor that cannot be read does not cost the others.
func TestScanWinnersBestFirst(t *testing.T) {
	meta := scanMeta(t, `{"competitor_scan": {"scanned_at": "2026-12-28T04:47:30Z", "share_used": true, "competitors": [
		{"query": "a", "winners": [
			{"ad_creative_id": "A1", "format": "TEXT", "total_days_shown": 20, "score": 20},
			{"ad_creative_id": "A2", "format": "video", "total_days_shown": 900, "score": 1800, "still_running": true, "tags": {"relevance": "unrelated", "hook_type": "question"}}]},
		{"query": "b", "winners": null},
		{"query": "odd", "winners": "none"},
		{"query": "c", "winners": [
			{"ad_creative_id": "C1", "format": "video", "total_days_shown": 60, "score": 120, "still_running": true},
			{"ad_creative_id": "C2", "format": "image", "total_days_shown": 50, "score": 100, "still_running": true, "tags": {"relevance": "very relevant"}},
			{"ad_creative_id": "C1", "format": "video", "total_days_shown": 60, "score": 120, "still_running": true},
			{"ad_creative_id": "C3", "format": "image", "total_days_shown": 0}]}
	]}}`)
	scan := ReadScan(meta)
	if len(scan.Competitors) != 3 || !scan.ShareUsed || scan.At().IsZero() {
		t.Fatalf("three readable competitors: %+v", scan)
	}
	if scan.Competitors[1].Winners == nil {
		t.Fatal("no winners is an empty list, never null")
	}
	var ids []string
	for _, w := range scan.Winners() {
		ids = append(ids, w.CreativeID)
	}
	if got := strings.Join(ids, " "); got != "C2 C1 A1" {
		t.Fatalf("best first, close to the business counts more: %s", got)
	}
	s := marketSignals(meta)
	if len(s.Patterns) != 3 || !strings.HasPrefix(s.Patterns[0], "image ad that ran 50 days, still running; relevance: very relevant") || !strings.HasPrefix(s.Patterns[2], "text ad") {
		t.Fatalf("the writers get the same order: %v", s.Patterns)
	}
}

// Ten patterns are the ten best, not the first competitor's.
func TestMarketSignalsTakeTheBestOfAll(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"competitor_scan": {"competitors": [{"query": "first", "winners": [`)
	for i := 0; i < 12; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"format": "text", "total_days_shown": ` + string(rune('1'+i%9)) + `}`)
	}
	b.WriteString(`]}, {"query": "last", "winners": [{"format": "video", "total_days_shown": 300, "still_running": true}]}]}}`)
	s := marketSignals(scanMeta(t, b.String()))
	if len(s.Patterns) != maxSignalPatterns || s.Patterns[0] != "video ad that ran 300 days, still running" {
		t.Fatalf("the longest running ad of the last competitor leads: %v", s.Patterns)
	}
	seen := map[string]bool{}
	for _, p := range s.Patterns {
		if seen[p] {
			t.Fatalf("the same shape twice: %v", s.Patterns)
		}
		seen[p] = true
	}
}

func TestReadScanEmpty(t *testing.T) {
	for _, meta := range []map[string]any{nil, {}, {CompetitorScanKey: "x"}, {CompetitorScanKey: map[string]any{"competitors": "x"}}} {
		if s := ReadScan(meta); len(s.Competitors) != 0 || !s.At().IsZero() || len(s.Winners()) != 0 {
			t.Fatalf("nothing stored reads as nothing: %+v", s)
		}
	}
}
