package main

import (
	"encoding/json"
	"testing"

	"github.com/bengobox/marketflow-api/internal/platform/leadscoring"
)

// The lead scoring rules every tenant inherits (owner, 2026-12-02) parse and pass the same checks
// as a tenant's own rules.
func TestSeededScoringRulesAreValid(t *testing.T) {
	for _, d := range runAdsDefaults {
		if d.key != leadscoring.Key {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(d.value), &m); err != nil {
			t.Fatal(err)
		}
		rules := leadscoring.Parse(m)
		if len(rules) != 10 {
			t.Fatalf("want the 10 default rules, got %d", len(rules))
		}
		if err := leadscoring.Validate(rules); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("leads.scoring.rules is not seeded")
}
