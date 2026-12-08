package learning

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A dynamic boost's proven hook names the version in the learning loop, over the hook it opens on.
func TestHookOfPrefersTheProvenHook(t *testing.T) {
	v := &ent.CreativeVersion{
		Copy:     map[string]any{"headline": "Bread"},
		Metadata: map[string]any{},
	}
	if got := hookOf(v); got != "Bread" {
		t.Fatalf("without a proven hook: %q", got)
	}
	v.Metadata[ProvenHookKey] = map[string]any{"hook": " Hungry? ", "campaign_id": "c1"}
	if got := hookOf(v); got != "Hungry?" {
		t.Fatalf("with a proven hook: %q", got)
	}
	if ProvenHookOf(map[string]any{}) != "" {
		t.Fatal("no proven hook")
	}
}
