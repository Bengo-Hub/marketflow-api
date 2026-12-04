package admin

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

// The AI use part of the cost and margin report (owner, 2026-12-04, decisions log "Plans and
// credits review"): marketflow-ai's measured AI cost per tenant and kind of use (its cost
// ledger, kept in subscriptions-api as ai_cost_usd usage events), the cost of one unit of each
// fixed-credit output against the credits it brings in, and each MarketFlow plan's price against
// the most its included credits and free use can cost. Anything under the margin floor is
// flagged. Plan prices are not changed here; the numbers go to the owner.

// AIUsageSource reads the measured AI cost and the plans (subscriptions.Client).
type AIUsageSource interface {
	UsageByKind(ctx context.Context, metric, service string, from, to time.Time) ([]subscriptions.UsageKindRow, error)
	ServicePlans(ctx context.Context, service string) ([]subscriptions.PlanSnapshot, error)
}

// aiUnitCredits is what one unit of a measured kind brings in, in credits: a paid chat turn or
// help call is one credit per block of turnsPerCredit turns, a team turn the chat turn price, a
// script its price. Free use and media (priced from its own cost) have no fixed price.
func aiUnitCredits(kind string, out map[string]int) (float64, bool) {
	const turnsPerCredit = 5 // marketflow-ai chatallowance.DefaultTurnsPerCredit
	switch kind {
	case "chat_paid", "help_paid":
		return float64(out["chat_turn"]) / turnsPerCredit, true
	case "team":
		return float64(out["chat_turn"]), true
	case "script":
		return float64(out["script"]), true
	}
	return 0, false
}

// aiKindLine is one kind of use over the month, all tenants.
type aiKindLine struct {
	Kind        string  `json:"kind"`
	Free        bool    `json:"free"`
	CostUSD     float64 `json:"cost_usd"`
	CostKES     float64 `json:"cost_kes"`
	Units       int64   `json:"units"`
	UnitCostKES float64 `json:"unit_cost_kes,omitempty"`
	// UnitCredits and UnitRevenueKES are what one unit is charged; Margin is null for free use
	// and for kinds priced from their own cost (media).
	UnitCredits    *float64 `json:"unit_credits,omitempty"`
	UnitRevenueKES float64  `json:"unit_revenue_kes,omitempty"`
	Margin         *float64 `json:"margin"`
	BelowFloor     bool     `json:"below_floor"`
}

// aiPlanLine is one MarketFlow plan's price against the most its AI can cost in a month.
type aiPlanLine struct {
	Code            string  `json:"code"`
	PriceKES        float64 `json:"price_kes"`
	IncludedCredits int     `json:"included_credits"`
	FreeTurnsDaily  int     `json:"free_turns_daily"`
	// CreditsCostKES is the most the included credits can cost in provider fees (each credit
	// covers at most credit_cost_basis / ((1+fx_buffer)(1+retry_overhead)) KES); FreeBudgetKES
	// the most the free turns may cost before they stop (ai.free_use_budget).
	CreditsCostKES   float64  `json:"credits_cost_kes"`
	FreeBudgetKES    float64  `json:"free_budget_kes"`
	WorstCaseCostKES float64  `json:"worst_case_cost_kes"`
	Margin           *float64 `json:"margin"`
	BelowFloor       bool     `json:"below_floor"`
}

// aiUseReport is the report's AI use section.
type aiUseReport struct {
	CostUSD float64      `json:"cost_usd"`
	CostKES float64      `json:"cost_kes"`
	FreeKES float64      `json:"free_cost_kes"`
	Tenants int          `json:"tenants"`
	Kinds   []aiKindLine `json:"kinds"`
	Plans   []aiPlanLine `json:"plans"`
	// MaxFreeKESTenant is the highest free-use cost of one tenant this month.
	MaxFreeKESTenant float64  `json:"max_free_cost_kes_one_tenant"`
	Notes            []string `json:"notes,omitempty"`
}

// creditCostKES is the most provider cost one credit can stand for.
func creditCostKES(reg registryPricing) float64 {
	return reg.CreditCostBasis / ((1 + reg.FXBuffer) * (1 + reg.RetryOverhead))
}

// buildAIUse turns the measured rows and the plans into the AI use section. freeBudget gives a
// plan's free-use budget under the platform rule.
func buildAIUse(rows []subscriptions.UsageKindRow, plans []subscriptions.PlanSnapshot, reg registryPricing,
	fx, creditKES float64, freeBudget func(p subscriptions.PlanSnapshot) float64) aiUseReport {
	out := aiUseReport{Kinds: []aiKindLine{}, Plans: []aiPlanLine{}}
	byKind := map[string]*aiKindLine{}
	tenants := map[string]bool{}
	freeByTenant := map[string]float64{}
	for _, r := range rows {
		tenants[r.TenantID] = true
		l := byKind[r.Kind]
		if l == nil {
			l = &aiKindLine{Kind: r.Kind, Free: strings.HasSuffix(r.Kind, "_free")}
			byKind[r.Kind] = l
		}
		l.CostUSD += r.Value
		l.Units += int64(r.Count)
		out.CostUSD += r.Value
		if l.Free {
			freeByTenant[r.TenantID] += r.Value * fx
		}
	}
	out.Tenants = len(tenants)
	for _, l := range byKind {
		l.CostUSD = round(l.CostUSD, 4)
		l.CostKES = round(l.CostUSD*fx, 2)
		if l.Free {
			out.FreeKES += l.CostKES
		}
		if l.Units > 0 {
			l.UnitCostKES = round(l.CostKES/float64(l.Units), 4)
		}
		if credits, ok := aiUnitCredits(l.Kind, reg.OutputCredits); ok {
			c := credits
			l.UnitCredits = &c
			l.UnitRevenueKES = round(credits*creditKES, 4)
			if l.Units > 0 && l.UnitRevenueKES > 0 {
				m := round((l.UnitRevenueKES-l.UnitCostKES)/l.UnitRevenueKES, 4)
				l.Margin = &m
				l.BelowFloor = m < reg.MarginFloor
			}
		}
		out.Kinds = append(out.Kinds, *l)
	}
	sort.Slice(out.Kinds, func(i, j int) bool { return out.Kinds[i].CostKES > out.Kinds[j].CostKES })
	for _, v := range freeByTenant {
		out.MaxFreeKESTenant = max(out.MaxFreeKESTenant, round(v, 2))
	}
	out.CostUSD = round(out.CostUSD, 4)
	out.CostKES = round(out.CostUSD*fx, 2)
	out.FreeKES = round(out.FreeKES, 2)

	perCredit := creditCostKES(reg)
	for _, p := range plans {
		if p.Currency != "" && p.Currency != "KES" {
			continue
		}
		line := aiPlanLine{Code: p.Code, PriceKES: p.BasePrice, IncludedCredits: max(p.Limits["ai_credits_monthly"], 0),
			FreeTurnsDaily: p.Limits["chat_turns_daily"]}
		line.CreditsCostKES = round(float64(line.IncludedCredits)*perCredit, 2)
		if freeBudget != nil {
			line.FreeBudgetKES = freeBudget(p)
		}
		line.WorstCaseCostKES = round(line.CreditsCostKES+line.FreeBudgetKES, 2)
		if line.PriceKES > 0 {
			m := round((line.PriceKES-line.WorstCaseCostKES)/line.PriceKES, 4)
			line.Margin = &m
			line.BelowFloor = m < reg.MarginFloor
		} else {
			// A free plan earns nothing: its free use is the most it can lose per tenant a month.
			line.BelowFloor = line.WorstCaseCostKES > 0
		}
		out.Plans = append(out.Plans, line)
	}
	sort.Slice(out.Plans, func(i, j int) bool { return out.Plans[i].PriceKES < out.Plans[j].PriceKES })
	out.Notes = []string{
		"Costs are estimates from the routing policy's list prices; streamed chat replies are estimated from their length.",
		"A free plan has no revenue: its free-use budget is the most one tenant on it can cost a month.",
		"Ticketing's AI outputs and background jobs without a tenant are not in the ledger yet.",
	}
	return out
}

// WithAIUsage adds the AI use section (measured AI cost, unit margins and plan check) to the
// report. freeBudget gives a plan's free-use budget under the platform rule.
func (h *CostReportHandler) WithAIUsage(src AIUsageSource, freeBudget func(ctx context.Context, p subscriptions.PlanSnapshot) float64) *CostReportHandler {
	h.aiUsage, h.freeBudget = src, freeBudget
	return h
}

// aiUse reads and builds the AI use section; nil when it is not wired or cannot be read (the
// media report still answers, with a gap noted).
func (h *CostReportHandler) aiUse(ctx context.Context, start, end time.Time, reg registryPricing, fx, creditKES float64) (*aiUseReport, error) {
	if h.aiUsage == nil {
		return nil, nil
	}
	rows, err := h.aiUsage.UsageByKind(ctx, "ai_cost_usd", "marketflow", start, end)
	if err != nil {
		return nil, err
	}
	plans, err := h.aiUsage.ServicePlans(ctx, "marketflow")
	if err != nil {
		return nil, err
	}
	budget := func(p subscriptions.PlanSnapshot) float64 {
		if h.freeBudget == nil {
			return 0
		}
		return h.freeBudget(ctx, p)
	}
	r := buildAIUse(rows, plans, reg, fx, creditKES, budget)
	return &r, nil
}
