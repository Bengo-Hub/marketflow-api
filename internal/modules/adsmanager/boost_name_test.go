package adsmanager

import (
	"strings"
	"testing"
	"time"
)

func TestBoostName(t *testing.T) {
	day := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	if got := boostName("  POS for   small shops ", "leads", day); got != "POS for small shops · Leads · 8 Dec 2026" {
		t.Fatalf("got %q", got)
	}
	if got := boostName("", "whatsapp", day); got != "Boost · WhatsApp chats · 8 Dec 2026" {
		t.Fatalf("got %q", got)
	}
	long := boostName(strings.Repeat("a", 90), "traffic", day)
	if !strings.HasPrefix(long, strings.Repeat("a", 59)+"…") || !strings.HasSuffix(long, "· Website visits · 8 Dec 2026") {
		t.Fatalf("got %q", long)
	}
}
