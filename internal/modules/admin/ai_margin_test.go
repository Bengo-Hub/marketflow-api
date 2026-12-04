package admin

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

func TestBuildAIUseUnitsAndPlans(t *testing.T) {
	reg, _ := decodeRegistryPricing("")
	rows := []subscriptions.UsageKindRow{
		{TenantID: "a", Kind: "chat_free", Value: 0.10, Count: 40},
		{TenantID: "b", Kind: "chat_free", Value: 0.30, Count: 60},
		{TenantID: "a", Kind: "team", Value: 0.50, Count: 10},
		{TenantID: "a", Kind: "chat_paid", Value: 0.20, Count: 10},
	}
	plans := []subscriptions.PlanSnapshot{
		{Code: "MARKETFLOW_STARTER", BasePrice: 0, Currency: "KES", Limits: map[string]int{"chat_turns_daily": 10}},
		{Code: "MARKETFLOW_LITE", BasePrice: 1500, Currency: "KES", Limits: map[string]int{"ai_credits_monthly": 50, "chat_turns_daily": 30}},
	}
	budget := func(p subscriptions.PlanSnapshot) float64 {
		if p.BasePrice > 0 {
			return p.BasePrice * 0.25
		}
		return 150
	}
	r := buildAIUse(rows, plans, reg, 130, 10, budget)
	if r.Tenants != 2 || r.FreeKES != 52 || r.MaxFreeKESTenant != 39 {
		t.Fatalf("totals = %+v", r)
	}
	kinds := map[string]aiKindLine{}
	for _, k := range r.Kinds {
		kinds[k.Kind] = k
	}
	// A team turn: 1 credit (KES 10) against KES 6.5 of cost: 35% margin, above the floor.
	if team := kinds["team"]; team.Margin == nil || *team.Margin != 0.35 || team.BelowFloor {
		t.Fatalf("team = %+v", team)
	}
	// A paid chat turn: a fifth of a credit (KES 2) against KES 2.6: a loss, flagged.
	if chat := kinds["chat_paid"]; chat.Margin == nil || !chat.BelowFloor {
		t.Fatalf("chat_paid = %+v", chat)
	}
	if free := kinds["chat_free"]; free.Margin != nil || !free.Free || free.Units != 100 {
		t.Fatalf("chat_free = %+v", free)
	}
	starter, lite := r.Plans[0], r.Plans[1]
	if starter.Code != "MARKETFLOW_STARTER" || !starter.BelowFloor || starter.WorstCaseCostKES != 150 {
		t.Fatalf("starter = %+v", starter)
	}
	// Lite: 50 credits at most KES 4.14 each (207.04) plus a KES 375 budget against KES 1,500.
	if lite.CreditsCostKES != 207.04 || lite.WorstCaseCostKES != 582.04 || lite.BelowFloor || lite.Margin == nil {
		t.Fatalf("lite = %+v", lite)
	}
}
