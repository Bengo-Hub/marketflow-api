package marketingos

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

func TestFreeBudgetKES(t *testing.T) {
	lite := &subscriptions.PlanSnapshot{Code: "MARKETFLOW_LITE", BasePrice: 1500, Currency: "KES"}
	starter := &subscriptions.PlanSnapshot{Code: "MARKETFLOW_STARTER", BasePrice: 0, Currency: "KES"}
	usd := &subscriptions.PlanSnapshot{Code: "X", BasePrice: 20, Currency: "USD"}
	cases := []struct {
		name   string
		rules  freeUseRules
		exempt bool
		plan   *subscriptions.PlanSnapshot
		want   float64
	}{
		{"a quarter of a paid plan", defaultFreeUseRules, false, lite, 375},
		{"free plan gets the fixed amount", defaultFreeUseRules, false, starter, 150},
		{"unknown plan gets the fixed amount", defaultFreeUseRules, false, nil, 150},
		{"a plan in another currency gets the fixed amount", defaultFreeUseRules, false, usd, 150},
		{"the platform tenant has no budget", defaultFreeUseRules, true, lite, 0},
		{"off means no budget", freeUseRules{Pct: 25, FreePlanKES: 150, Off: true}, false, lite, 0},
	}
	for _, c := range cases {
		if got := freeBudgetKES(c.rules, c.exempt, c.plan); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestFreeUseRulesFrom(t *testing.T) {
	r := freeUseRulesFrom(map[string]any{"pct_of_price": 10.0, "free_plan_kes": 80.0})
	if r.Pct != 10 || r.FreePlanKES != 80 || r.Off {
		t.Fatalf("rules = %+v", r)
	}
	r = freeUseRulesFrom(map[string]any{"pct_of_price": 500.0, "free_plan_kes": -1.0})
	if r != defaultFreeUseRules {
		t.Fatalf("out of range values must keep the defaults, got %+v", r)
	}
	if freeUseRulesFrom(nil) != defaultFreeUseRules {
		t.Fatal("no row keeps the defaults")
	}
}
