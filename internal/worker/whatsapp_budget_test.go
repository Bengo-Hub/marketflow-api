package worker

import "testing"

// Only MarketFlow's own budget buttons are read; anything else goes on to the assistant.
func TestBudgetReplyOf(t *testing.T) {
	id := "7f1c2e3a-0b4d-4e5f-8a6b-9c0d1e2f3a4b"
	if a, got, ok := budgetReplyOf("mf:budget:yes:" + id); !ok || a != "approve" || got.String() != id {
		t.Fatalf("approve: %q %v %v", a, got, ok)
	}
	if a, _, ok := budgetReplyOf("mf:budget:no:" + id); !ok || a != "dismiss" {
		t.Fatalf("dismiss: %q %v", a, ok)
	}
	for _, s := range []string{"", "mf:yes:r1:4821", "mf:budget:yes:not-a-uuid", "mf:budget:maybe:" + id} {
		if _, _, ok := budgetReplyOf(s); ok {
			t.Errorf("%q read as a budget button", s)
		}
	}
}
