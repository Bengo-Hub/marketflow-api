package adcampaigns

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// The daily budget throttle (owner 2026-12-01, after the Codevertex Performance Max campaign spent
// USD 25.09 against a USD 15 limit). Pausing at the limit is too late on its own: Google may spend
// up to twice a campaign's daily budget in a day and reports the spend one to three hours late, so
// a check every half hour cannot hold a limit. While MarketFlow holds a campaign's total limit and
// the platform keeps a daily budget, the daily budget set on the platform is therefore the lower of
// the owner's choice and what is left divided by the platform's overdelivery (half of it for
// Google). Even a full overdelivery day then stays within the limit, whatever the spend lag, because
// the platform bounds the whole day's spend, including the part not reported yet. When what is left
// would need a daily budget under the platform's lowest, the campaign is paused instead. The owner's
// choice stays in the hold (Hold.Chosen) and comes back once the limit is raised. The budget guard
// applies this on every tick, and every budget change goes through it before it is sent.

// Service config keys (platform row, tenant row over it).
const (
	// KeyGuardOverdelivery is how many times its daily budget a platform may spend in a day; the
	// throttle divides what is left by it. Default 2 (Google's rule; Meta's own is 1.75), 1 to 4.
	KeyGuardOverdelivery = "ads.budget_guard.overdelivery"
	// KeyGuardMinDailyPrefix + platform is the lowest daily budget the throttle sets, as
	// "<amount> <currency>"; under it the campaign is paused. Defaults in throttleFloors.
	KeyGuardMinDailyPrefix = "ads.budget_guard.min_daily."
)

// throttleFloors are the lowest daily budgets the throttle sets when the config has no row. Google
// publishes no minimum (adbudget's USD 10 is MarketFlow's floor for a new campaign, not Google's),
// so USD 1 keeps a near-limit campaign running on small amounts; Meta's lowest ad set budget is
// USD 1 and TikTok's ad group minimum is USD 20.
var throttleFloors = map[string]adbudget.Money{
	Google: {Amount: 1, Currency: "USD"},
	Meta:   {Amount: 1, Currency: "USD"},
	TikTok: {Amount: 20, Currency: "USD"},
}

// KindBudgetThrottle is a record of the throttle lowering a daily budget or putting it back.
const KindBudgetThrottle = "budget_throttle"

// throttlePlan is what the throttle does for one campaign.
type throttlePlan struct {
	On        bool    // MarketFlow holds a limit on a daily budget it can change
	Chosen    float64 // the owner's daily budget
	Daily     float64 // the daily budget to have on the platform (0 when pausing)
	Current   float64 // the daily budget on the platform when the plan was made
	Remaining float64 // limit minus spend
	Floor     float64 // the lowest daily budget the throttle sets
	Factor    float64 // the platform's overdelivery
	Throttled bool    // Daily is under Chosen
	Pause     bool    // even Floor would go over the limit
	Near      bool    // what is left is under Factor days of the owner's budget: check every tick
	Wrote     bool    // the daily budget on the platform was changed
	Currency  string
	Platform  string
}

// throttle is the throttle's arithmetic: the daily budget to set while a limit of capAmt is held,
// spent so far, the owner's daily budget chosen, the platform's lowest floor and its overdelivery.
func throttle(capAmt, spent, chosen, floor, factor float64) throttlePlan {
	if factor < 1 {
		factor = 1
	}
	if floor <= 0 {
		floor = 0.01
	}
	p := throttlePlan{Chosen: chosen, Daily: chosen, Floor: floor, Factor: factor}
	if capAmt <= 0 || chosen <= 0 {
		return p
	}
	p.On = true
	p.Remaining = math.Round((capAmt-spent)*100) / 100
	p.Near = p.Remaining < factor*chosen
	allowed := math.Floor(p.Remaining/factor*100+1e-9) / 100
	switch {
	case chosen <= allowed:
	case allowed < floor:
		p.Daily, p.Pause = 0, true
	default:
		p.Daily, p.Throttled = allowed, true
	}
	return p
}

// throttleable says whether the throttle can change this campaign's daily budget.
func throttleable(b Budget) bool {
	return b.Mode == ModeDaily && b.Can.Daily && !b.Guided && b.SpendKnown && b.Daily > 0
}

// overdelivery is the factor the throttle divides by.
func (s *Service) overdelivery(ctx context.Context, tid uuid.UUID) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(svcconfig.Value(ctx, s.db, tid, KeyGuardOverdelivery)), 64); err == nil && v >= 1 && v <= 4 {
		return v
	}
	return 2
}

// throttleFloor is the platform's lowest daily budget for the throttle in the account currency.
// Without an exchange rate it falls back to MarketFlow's own minimum, which pauses sooner.
func (s *Service) throttleFloor(ctx context.Context, tid uuid.UUID, b Budget) float64 {
	m, ok := adbudget.ParseMoney(svcconfig.Value(ctx, s.db, tid, KeyGuardMinDailyPrefix+b.Platform))
	if !ok {
		if m, ok = throttleFloors[b.Platform]; !ok {
			m = adbudget.Money{Amount: 1, Currency: "USD"}
		}
	}
	if strings.EqualFold(m.Currency, b.Currency) {
		return m.Amount
	}
	if r := s.rate(); r != nil {
		if k, ok := r(ctx, m.Currency, b.Currency); ok {
			return math.Ceil(m.Amount*k*100) / 100
		}
	}
	if b.MinDaily > 0 {
		return b.MinDaily
	}
	return m.Amount
}

// planThrottle works out the throttle for a change ch (empty for the guard) on a campaign read as
// cur, and the change to send: ch with the daily budget the throttle allows. When it pauses, no
// daily budget is sent.
func (s *Service) planThrottle(ctx context.Context, acc *ent.ConnectedAccount, ext string, cur Budget, ch BudgetChange) (throttlePlan, BudgetChange) {
	send := ch
	h := holdOf(s.reload(ctx, acc), ext)
	capAmt := h.Cap
	if ch.Cap != nil {
		capAmt = *ch.Cap // a limit the platform turns out to keep itself is put back by the guard
	}
	chosen := cur.Daily
	if h.Chosen > 0 && h.Throttled > 0 && math.Abs(cur.Daily-h.Throttled) < 0.005 {
		chosen = h.Chosen // still the throttle's amount; a different one was set on the platform
	}
	if ch.Daily != nil {
		chosen = *ch.Daily
	}
	if !throttleable(cur) {
		return throttlePlan{Chosen: chosen, Daily: chosen}, send
	}
	p := throttle(capAmt, cur.Spent, chosen, s.throttleFloor(ctx, acc.TenantID, cur), s.overdelivery(ctx, acc.TenantID))
	p.Currency, p.Platform, p.Current = cur.Currency, cur.Platform, cur.Daily
	switch {
	case p.Pause:
		send.Daily = nil
	case math.Abs(p.Daily-cur.Daily) >= 0.005:
		d := p.Daily
		send.Daily = &d
	}
	return p, send
}

// keepThrottle stores the owner's choice, the amount set and the near flag on the hold.
func (s *Service) keepThrottle(ctx context.Context, acc *ent.ConnectedAccount, ext string, p throttlePlan) error {
	h := holdOf(s.reload(ctx, acc), ext)
	chosen, set, near := 0.0, 0.0, p.On && p.Near
	switch {
	case p.Throttled:
		chosen, set = p.Chosen, p.Daily
	case p.Pause && math.Abs(p.Chosen-p.Current) >= 0.005:
		chosen, set = p.Chosen, p.Current // paused with the platform's amount left as it was
	}
	if h.Chosen == chosen && h.Throttled == set && h.Near == near {
		return nil
	}
	h.Chosen, h.Throttled, h.Near = chosen, set, near
	var val any = h
	if h.empty() {
		val = nil
	}
	return patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): val})
}

// times is the overdelivery in words.
func times(f float64) string {
	if f == 2 {
		return "twice"
	}
	return trimMoney(f) + " times"
}

// note says in plain words what the throttle does to a campaign ("" when it does nothing).
func (p throttlePlan) note() string {
	m := func(v float64) string { return p.Currency + " " + trimMoney(v) }
	name := adbudget.Name(p.Platform)
	switch {
	case p.Pause:
		return fmt.Sprintf("%s may spend up to %s the daily budget, and %s left is under what even %s a day could overspend, so MarketFlow pauses the campaign until the limit is raised",
			name, times(p.Factor), m(p.Remaining), m(p.Floor))
	case p.Throttled:
		return fmt.Sprintf("%s may spend up to %s the daily budget, so MarketFlow sets %s a day until the limit is raised (your daily budget of %s comes back then)",
			name, times(p.Factor), m(p.Daily), m(p.Chosen))
	}
	return ""
}

// throttleRec is the guard's record of a throttle change on the card.
func (s *Service) throttleRec(acc *ent.ConnectedAccount, ext string, b Budget, h Hold, p throttlePlan) BudgetRec {
	m := func(v float64) string { return p.Currency + " " + trimMoney(v) }
	rec := BudgetRec{Platform: b.Platform, AccountID: acc.ID.String(), CampaignID: ext, Kind: KindBudgetThrottle,
		Key: KindBudgetThrottle + ":" + ext + ":" + s.now().UTC().Format("20060102T150405"), Status: RecApplied, By: "MarketFlow", Currency: p.Currency}
	spent := fmt.Sprintf("Spent %s of the %s limit", m(b.Spent), m(h.Cap))
	if p.Throttled {
		rec.Title = "Lowered the daily budget near your total limit"
		rec.Points = []string{spent, "Daily budget " + m(b.Daily) + " to " + m(p.Daily), p.note()}
	} else {
		rec.Title = "Daily budget back to your choice"
		rec.Points = []string{spent, "Daily budget " + m(b.Daily) + " to " + m(p.Daily)}
		if h.Cap <= 0 {
			rec.Points[0] = "MarketFlow no longer holds a total limit for this campaign"
		}
	}
	return rec
}

// dailyOf is the owner's daily budget: their choice while the throttle holds a lower one.
func dailyOf(b Budget) float64 {
	if b.ChosenDaily > 0 {
		return b.ChosenDaily
	}
	return b.Daily
}
