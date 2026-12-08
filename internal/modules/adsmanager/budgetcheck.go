package adsmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
)

// budgetRate converts between currencies with the same treasury rates as the plan.
func (h *Handler) budgetRate() adbudget.Rate {
	return func(ctx context.Context, from, to string) (float64, bool) {
		a, ok1 := h.kesPer(ctx, from)
		b, ok2 := h.kesPer(ctx, to)
		if !ok1 || !ok2 {
			return 0, false
		}
		return a / b, true
	}
}

// CheckBudget runs the shared budget check with the tenant's platform minimums. An empty
// currency is the tenant's Run ads currency.
func (h *Handler) CheckBudget(ctx context.Context, tid uuid.UUID, in adbudget.Input) adbudget.Result {
	if strings.TrimSpace(in.Currency) == "" {
		in.Currency = h.tenantCurrency(ctx, tid)
	}
	if in.Floors == nil {
		in.Floors = adbudget.Floors(ctx, h.DB, tid)
	}
	return adbudget.Check(ctx, in, adbudget.MinimumsUSD(ctx, h.DB, tid), h.budgetRate())
}

// boostQuote is quote with MarketFlow's Meta floor (ads.min_daily_budget.meta) on top of the
// account's own minimum, for the Boost dialog, its launch and the WhatsApp boost. Run ads checks
// the floor over all its platforms instead (applyBudgetCheck).
func (h *Handler) boostQuote(ctx context.Context, tid uuid.UUID, in QuoteInput) (Quote, *ent.ConnectedAccount, string, error) {
	q, acc, tok, err := h.quote(ctx, tid, in)
	if err != nil || q.Days <= 0 || q.Currency == "" {
		return q, acc, tok, err
	}
	res := h.CheckBudget(ctx, tid, adbudget.Input{Platforms: []string{adbudget.Meta}, Days: q.Days, DailyBudget: float64(q.Budget) / float64(q.Days), Currency: q.Currency})
	if len(res.Platform) == 1 && res.Platform[0].MinDaily > 0 {
		floor := int64(res.Platform[0].MinDaily) * int64(q.Days)
		if floor > q.MinBudget {
			if q.Budget > 0 && q.Budget < floor && q.Budget >= q.MinBudget {
				q.Blockers = append(q.Blockers, fmt.Sprintf("Meta needs at least %s a day%s, so %d days need at least %s",
					money(int64(res.Platform[0].MinDaily), q.Currency), adbudget.AboutUSD(q.Currency, res.Platform[0].MinDailyUSD), q.Days, money(floor, q.Currency)))
			}
			q.MinBudget = floor
		}
		q.RecommendedBudget = max(q.Budget, q.MinBudget)
	}
	if q.BudgetMode == BudgetDaily {
		q.MinDaily = ceilDiv(q.MinBudget, int64(q.Days))
	}
	return q, acc, tok, nil
}

// planCheckIn keeps what a platform's checklist needs from building its part of the plan.
func planCheckIn(pc *planCtx, pp PlatformPlan, in runads.TierInput, cur string) checkIn {
	ci := checkIn{pp: pp, cur: cur, past: in.Past}
	if pp.Platform == runads.Meta {
		ci.accountMin = pc.metaMin
	}
	if pc.tenant != nil {
		if cc := countryCodes(pc.tenant); len(cc) > 0 {
			ci.country = cc[0]
		}
	}
	switch pp.Platform {
	case runads.Google:
		for _, o := range in.Options {
			if o.Recommended {
				ci.googleRec = o.Daily
			}
		}
		if gt := pc.google; gt != nil {
			head, long, desc := googleTexts(pc, gt.finalURL)
			ci.headlines, ci.longHeads, ci.descs, ci.pictures = len(head), len(long), len(desc), len(gt.pictures)
			ci.leadMap = googleLeadMapped(gt)
		}
	case runads.Meta:
		if pc.meta != nil {
			ci.objective = pc.meta.Objective
		}
	case runads.TikTok:
		ci.tiktokPixel = pc.tiktokAPI != nil && pc.tiktokAPI.pixel != ""
	}
	return ci
}

// applyBudgetCheck runs the shared budget check over the platforms switched on: a platform under
// its lowest daily budget gets a blocker, a cap that cannot hold the days says the cap it needs,
// and every platform gets its pre-launch checklist.
func (h *Handler) applyBudgetCheck(ctx context.Context, tid uuid.UUID, plan *RunPlan, checks map[string]checkIn) {
	cur := plan.Currency
	in := adbudget.Input{Days: plan.Days, Daily: map[string]float64{}, TotalCap: float64(plan.TotalCap), Currency: cur,
		AccountMin: map[string]adbudget.Money{}}
	for _, pp := range plan.Platforms {
		if pp.Enabled {
			in.Platforms = append(in.Platforms, pp.Platform)
			in.Daily[pp.Platform] = float64(pp.Daily)
			// The ad account's own live minimum (Meta's min_daily_budget, read by the quote).
			if m := checks[pp.Platform].accountMin; m.Amount > 0 {
				in.AccountMin[pp.Platform] = m
			}
		}
	}
	if len(in.Platforms) > 0 {
		res := h.CheckBudget(ctx, tid, in)
		plan.Budget = &res
		plan.Notes = append(plan.Notes, res.Notes...)
		for _, pr := range res.Platform {
			if pr.DailyOK || pr.Daily <= 0 {
				continue
			}
			for i := range plan.Platforms {
				if plan.Platforms[i].Platform == pr.Platform {
					plan.Platforms[i].Blockers = append(plan.Platforms[i].Blockers, fmt.Sprintf("%s needs at least %s a day%s; raise the daily budget",
						adbudget.Name(pr.Platform), money(int64(pr.MinDaily), cur), adbudget.AboutUSD(cur, pr.MinDailyUSD)))
				}
			}
		}
	}
	if plan.TotalCap > 0 {
		need := plan.Total
		if plan.Budget != nil {
			need = max(need, int64(math.Ceil(plan.Budget.RecommendedCap)))
		}
		switch {
		case plan.Total > plan.TotalCap:
			plan.Blockers = append(plan.Blockers, fmt.Sprintf("the plan totals %s %d, over your total cap of %s %d; lower a budget or the days, or raise the cap to %s",
				cur, plan.Total, cur, plan.TotalCap, money(need, cur)))
		case need > plan.TotalCap:
			plan.Blockers = append(plan.Blockers, fmt.Sprintf("the platform minimums for %d days need a total cap of at least %s; your cap is %s",
				plan.Days, money(need, cur), money(plan.TotalCap, cur)))
		}
	}
	for i := range plan.Platforms {
		pp := plan.Platforms[i]
		ci := checks[pp.Platform]
		ci.pp, ci.cap = pp, plan.TotalCap
		ci.otherTotal = plan.Total
		if pp.Enabled {
			ci.otherTotal -= pp.Total
		}
		if list := checklistFor(ci); list != nil {
			plan.Platforms[i].Checklist = list
		}
	}
}

// BudgetCheck handles POST /api/v1/ads/budget-check {platforms, days, daily?, daily_budget?,
// total_cap, currency}: each platform's lowest daily budget, whether the daily budgets for every
// day fit the cap, the smallest cap that holds the minimums, and a recommended daily budget and
// cap. The UI keeps its action button off until fits is true; create and launch check the same.
// @Summary Check an ad budget against the platform minimums and the total cap
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} adbudget.Result
// @Security bearerAuth
// @Router /ads/budget-check [post]
func (h *Handler) BudgetCheck(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in adbudget.Input
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	if in.Days > MaxDays {
		httpapi.Error(w, http.StatusBadRequest, "invalid_days", "ads run for 1 to 90 days", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, h.CheckBudget(r.Context(), tid, in))
}
