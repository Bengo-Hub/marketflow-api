package campaigns

import (
	"context"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
)

// BudgetChecker runs the shared ad budget check (adbudget) with the tenant's platform minimums.
type BudgetChecker func(ctx context.Context, tenantID uuid.UUID, in adbudget.Input) adbudget.Result

// WithBudgetCheck makes create and update refuse a paid campaign whose daily budget, days and
// total do not fit the platform's lowest daily budget (owner, 2026-11-29).
func (h *Handler) WithBudgetCheck(c BudgetChecker) *Handler {
	h.budget = c
	return h
}

// budgetFields are the values of a campaign the check reads.
type budgetFields struct {
	platform   string
	daily      float64
	total      float64
	currency   string
	start, end *time.Time
}

// runDays is how many days the run covers, counting a part day as a day (a start at 00:00 and an
// end at 23:59:59 the same day is 1); 0 when unknown. Hours, not dates, so a time zone offset
// in the stored times does not add a day.
func runDays(start, end *time.Time) int {
	if start == nil || end == nil || !end.After(*start) {
		return 0
	}
	return max(1, int(math.Ceil(end.Sub(*start).Hours()/24-1e-6)))
}

// budgetInput is the check's input for a campaign, ok false when nothing is to be checked: not a
// paid platform, or no budget at all. With dates the days and total are checked; without dates
// only the daily minimum is.
func budgetInput(f budgetFields) (adbudget.Input, bool) {
	p := strings.ToLower(strings.TrimSpace(f.platform))
	if !adbudget.Known(p) || (f.daily <= 0 && f.total <= 0) {
		return adbudget.Input{}, false
	}
	days := runDays(f.start, f.end)
	in := adbudget.Input{Platforms: []string{p}, Days: max(days, 1), Currency: f.currency}
	switch {
	case f.daily > 0:
		in.DailyBudget = f.daily
		if days > 0 {
			in.TotalCap = f.total
		}
	case days > 0:
		// Only a total over known dates: the daily budget is the total spread over the days.
		in.DailyBudget = f.total / float64(days)
	default:
		return adbudget.Input{}, false
	}
	return in, true
}

// refuseBudget writes the 400 and reports true when the campaign's budget does not fit.
func (h *Handler) refuseBudget(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, f budgetFields) bool {
	if h.budget == nil {
		return false
	}
	in, ok := budgetInput(f)
	if !ok {
		return false
	}
	res := h.budget(r.Context(), tenantID, in)
	if res.Fits {
		return false
	}
	httpapi.Error(w, http.StatusBadRequest, "budget_does_not_fit", strings.Join(res.Problems, " "), map[string]any{"budget": res})
	return true
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
