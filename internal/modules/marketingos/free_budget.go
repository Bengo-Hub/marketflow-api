package marketingos

import (
	"context"
	"math"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/google/uuid"
)

// FreeUseBudgetKey is the free AI use budget (owner, 2026-12-04, decisions log "Plans and credits
// review"): the free daily chat turns stop for the rest of the month once the tenant's
// month-to-date AI cost of free turns passes a share of its plan price, and turns then use
// bought credits like any turn past the free ones. svcconfig object, platform row with a
// tenant's fields over it: {"pct_of_price": 25, "free_plan_kes": 150, "off": false}.
const FreeUseBudgetKey = "ai.free_use_budget"

type freeUseRules struct {
	Pct         float64 // share of the plan's monthly price, in percent
	FreePlanKES float64 // the budget of a plan that costs nothing (Starter) or an unknown plan
	Off         bool
}

var defaultFreeUseRules = freeUseRules{Pct: 25, FreePlanKES: 150}

func freeUseRulesFrom(obj map[string]any) freeUseRules {
	r := defaultFreeUseRules
	if v, ok := obj["pct_of_price"].(float64); ok && v > 0 && v <= 100 {
		r.Pct = v
	}
	if v, ok := obj["free_plan_kes"].(float64); ok && v >= 0 && v <= 100000 {
		r.FreePlanKES = v
	}
	if b, ok := obj["off"].(bool); ok {
		r.Off = b
	}
	return r
}

// freeBudgetKES is the KES of AI cost a month the tenant's free turns may use: the rule's share
// of a KES plan price, else the free plan amount. 0 means no budget (the exempt platform
// tenant, or the rule turned off); marketflow-ai then never stops free turns on cost.
func freeBudgetKES(rules freeUseRules, exempt bool, plan *subscriptions.PlanSnapshot) float64 {
	if exempt || rules.Off {
		return 0
	}
	if plan != nil && plan.BasePrice > 0 && (plan.Currency == "" || plan.Currency == "KES") {
		return math.Round(plan.BasePrice*rules.Pct) / 100
	}
	return rules.FreePlanKES
}

// freeBudget reads the rule and the tenant's plan price.
func (s *Service) freeBudget(ctx context.Context, tenantID uuid.UUID, exempt bool, planCode string) float64 {
	if exempt {
		return 0
	}
	rules := freeUseRulesFrom(svcconfig.Object(ctx, s.db, tenantID, FreeUseBudgetKey))
	var plan *subscriptions.PlanSnapshot
	if s.subs != nil && planCode != "" {
		plan = s.subs.GetPlan(ctx, planCode)
	}
	return freeBudgetKES(rules, exempt, plan)
}

// PlatformFreeBudgetKES is a plan's free-use budget under the platform rule (no tenant
// override), for the platform margin check.
func PlatformFreeBudgetKES(ctx context.Context, db *ent.Client, plan *subscriptions.PlanSnapshot) float64 {
	return freeBudgetKES(freeUseRulesFrom(svcconfig.Object(ctx, db, uuid.Nil, FreeUseBudgetKey)), false, plan)
}
