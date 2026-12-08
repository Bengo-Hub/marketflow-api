// Package leadscoring holds the lead scoring ruleset as shared config (owner, 2026-12-02: critical
// defaults are seeded and inherited like shared config; a tenant customises later). The ruleset is
// the service config key leads.scoring.rules, a JSON object {"rules": [...]}: the platform row is
// the default every tenant inherits, a tenant row replaces it for that business.
package leadscoring

import (
	"fmt"
	"sort"
	"strings"
)

// Key is the service config key of the ruleset.
const Key = "leads.scoring.rules"

// Rule is one scoring rule: when every condition matches a lead, Delta points are added (or taken
// away when negative). Conditions is one {"field","op","value"} or {"conditions": [...]}.
type Rule struct {
	ID         string         `json:"id,omitempty"`
	Name       string         `json:"name"`
	Conditions map[string]any `json:"conditions"`
	Delta      int            `json:"score_delta"`
	SortOrder  int            `json:"sort_order"`
}

// Fields are the lead fields a condition can test; Ops the tests.
var (
	Fields = []string{"source", "lead_type", "status", "interest", "email", "phone", "utm_source", "utm_medium",
		"utm_campaign", "campaign", "funnel", "gclid", "score", "replies", "handoff_reason"}
	Ops = []string{"eq", "neq", "in", "contains", "gte", "lte", "exists", "missing"}
)

// MaxRules bounds a ruleset.
const MaxRules = 50

// Parse reads {"rules": [...]} in sort order; a rule without a name, a delta or conditions is
// skipped.
func Parse(m map[string]any) []Rule {
	list, _ := m["rules"].([]any)
	var out []Rule
	for i, x := range list {
		r, _ := x.(map[string]any)
		name, _ := r["name"].(string)
		delta, _ := r["score_delta"].(float64)
		cond, _ := r["conditions"].(map[string]any)
		if strings.TrimSpace(name) == "" || delta == 0 || cond == nil {
			continue
		}
		order := i
		if o, ok := r["sort_order"].(float64); ok {
			order = int(o)
		}
		out = append(out, Rule{ID: fmt.Sprintf("config:%d", i), Name: strings.TrimSpace(name), Conditions: cond, Delta: int(delta), SortOrder: order})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SortOrder < out[j].SortOrder })
	return out
}

// Validate checks a ruleset a tenant saves: at most MaxRules rules, each with a name, a non-zero
// delta between -100 and 100, and conditions on known fields with known tests.
func Validate(rules []Rule) error {
	if len(rules) > MaxRules {
		return fmt.Errorf("at most %d rules", MaxRules)
	}
	for i, r := range rules {
		if strings.TrimSpace(r.Name) == "" || len(r.Name) > 128 {
			return fmt.Errorf("rule %d needs a name of up to 128 characters", i+1)
		}
		if r.Delta == 0 || r.Delta < -100 || r.Delta > 100 {
			return fmt.Errorf("rule %q: points must be between -100 and 100 and not 0", r.Name)
		}
		conds := []map[string]any{r.Conditions}
		if list, ok := r.Conditions["conditions"].([]any); ok {
			conds = conds[:0]
			for _, x := range list {
				m, _ := x.(map[string]any)
				conds = append(conds, m)
			}
		}
		if len(conds) == 0 {
			return fmt.Errorf("rule %q needs a condition", r.Name)
		}
		for _, c := range conds {
			f, _ := c["field"].(string)
			op, _ := c["op"].(string)
			if !contains(Fields, f) || !contains(Ops, op) {
				return fmt.Errorf("rule %q: unknown field %q or test %q", r.Name, f, op)
			}
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
