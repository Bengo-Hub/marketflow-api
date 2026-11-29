package funnels

import (
	"strings"
	"testing"
)

func TestClipAtBoundary(t *testing.T) {
	if got := clipAtBoundary("Short text.", 240); got != "Short text." {
		t.Fatalf("short: %q", got)
	}
	long := "Fun coding classes for kids. " + strings.Repeat("Small groups and real projects every week ", 10)
	got := clipAtBoundary(long, 60)
	if strings.HasSuffix(got, " ") || len([]rune(got)) > 61 {
		t.Fatalf("too long or untrimmed: %q", got)
	}
	if !strings.HasSuffix(got, "…") && !strings.HasSuffix(got, ".") {
		t.Fatalf("ends mid-word: %q", got)
	}
	// A sentence end in the second half wins.
	s := strings.Repeat("a", 40) + ". " + strings.Repeat("word ", 20)
	if got := clipAtBoundary(s, 60); got != strings.Repeat("a", 40)+"." {
		t.Fatalf("sentence: %q", got)
	}
}
