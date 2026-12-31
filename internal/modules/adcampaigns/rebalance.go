package adcampaigns

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Budget moves between the Google Ads and TikTok parts of one Run ads plan (Sprint 19 L44, owner
// 2026-10-22: automatic inside the approved envelope). It reuses Sprint 18's optimiser rule
// unchanged (adsmanager.OptimiserLosers: after 48 hours and the minimum spend, a part costing at
// least twice the best part's cost per result is the loser) and the budget card's write path (write,
// read back, an ads.optimise record with Undo). Only the budget call differs per platform, and the
// budget sources already hold it (Google campaign budget, TikTok ad group or campaign budget).
//
// A move takes rebalanceShare of the loser's daily budget (or of what is left of its lifetime
// budget) and gives the same amount, converted, to the best part, so the plan's total never grows;
// the raise is also checked against the tenant's Run ads cap, and nothing moves when a rate is
// missing. The lower is written first: a raise that fails puts the lower back, so a half move never
// stays. Each move is emailed to the approving users (and sent on WhatsApp in their window), and
// both records carry Undo on the campaign page. A run moves at most once per ads.rebalance.every.
// Meta's part is left to its own ad-level optimiser: a boost's ad set budget is fixed at approval.

// Service config keys.
const (
	KeyRebalance      = "ads.rebalance"       // on (default) or off; a tenant row may turn it off
	KeyRebalanceEvery = "ads.rebalance.every" // default 48h, 24h to 14 days
)

// rebalanceShare is the part of the loser's budget a move takes (TikTok advises raising a budget
// by 30% or less at a time); rebalanceTick is how often runs are looked at; rebalanceMaxRuns
// bounds one look; minLive is the optimiser's 48 hours, checked before any platform read.
const (
	rebalanceShare   = 0.3
	rebalanceTick    = 6 * time.Hour
	rebalanceMaxRuns = 50
	minLive          = adsmanager.OptimiserMinLive
)

// minSpendKey and defaultMinSpend are the Sprint 18 optimiser's tenant minimum spend before any
// ad is judged (worker ad_insights.go), here in the tenant's currency.
const (
	minSpendKey     = "ads_min_spend_to_judge"
	defaultMinSpend = 500.0
)

// runPart is one platform's campaign of a Run ads plan.
type runPart struct {
	row     *ent.Campaign
	acc     *ent.ConnectedAccount
	bs      BudgetSource
	ext     string
	cur     Budget
	spend   float64 // in the tenant's currency
	results int64
}

// rebalanceRuns checks the Run ads plans with a Google and a TikTok part (called from the guard's
// tick, so one replica runs it per period).
func (g *Guard) rebalanceRuns(ctx context.Context) {
	s := g.Svc
	if strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, s.db, uuid.Nil, KeyRebalance)), "off") {
		return
	}
	now := s.now()
	rows, err := s.db.Campaign.Query().
		Where(campaign.PlatformIn(Google, TikTok), campaign.StatusEQ("active"), campaign.ConnectedAccountIDNotNil(),
			campaign.CreatedAtGT(now.AddDate(0, 0, -100)), campaign.EndDateGT(now.Add(24*time.Hour))).
		Order(ent.Asc(campaign.FieldCreatedAt)).Limit(500).All(ctx)
	if err != nil {
		g.Logger.Warn("rebalance: campaigns", zap.Error(err))
		return
	}
	type runID struct {
		tid uuid.UUID
		key string
	}
	runs := map[runID][]*ent.Campaign{}
	var order []runID
	for _, r := range rows {
		key, _ := r.Metadata["run_key"].(string)
		if key == "" {
			continue
		}
		id := runID{r.TenantID, key}
		if _, ok := runs[id]; !ok {
			order = append(order, id)
		}
		runs[id] = append(runs[id], r)
	}
	every := svcconfig.Duration(ctx, s.db, uuid.Nil, KeyRebalanceEvery, 48*time.Hour, 24*time.Hour, 14*24*time.Hour)
	looked := 0
	for _, id := range order {
		parts := runs[id]
		if len(parts) < 2 || ctx.Err() != nil || recentlyMoved(parts, now, every) || !liveLongEnough(parts, now) {
			continue
		}
		if looked >= rebalanceMaxRuns {
			return
		}
		looked++
		if strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, s.db, id.tid, KeyRebalance)), "off") {
			continue
		}
		if s.budget.AutoOK != nil && !s.budget.AutoOK(ctx, id.tid) {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if _, err := s.Rebalance(cctx, id.tid, parts); err != nil {
			g.Logger.Info("rebalance: run not moved", zap.String("tenant", id.tid.String()), zap.String("run", id.key), zap.Error(err))
		}
		cancel()
	}
}

// recentlyMoved says whether any part of the run moved within every.
func recentlyMoved(parts []*ent.Campaign, now time.Time, every time.Duration) bool {
	for _, p := range parts {
		if at, _ := p.Metadata["rebalanced_at"].(string); at != "" {
			if t, err := time.Parse(time.RFC3339, at); err == nil && now.Sub(t) < every {
				return true
			}
		}
	}
	return false
}

// liveLongEnough says whether the run started minLive ago (no platform is read before then).
func liveLongEnough(parts []*ent.Campaign, now time.Time) bool {
	for _, p := range parts {
		start := p.CreatedAt
		if p.StartDate != nil {
			start = *p.StartDate
		}
		if now.Sub(start) < minLive {
			return false
		}
	}
	return true
}

// Move is one budget move between two parts of a run.
type Move struct {
	From, To   BudgetRec
	FromAmount float64 // in the loser's currency
	ToAmount   float64 // in the winner's currency
}

// Rebalance judges one run's parts and moves budget from the loser to the best part; nil when
// nothing should move. Every write goes through the budget card's path.
func (s *Service) Rebalance(ctx context.Context, tid uuid.UUID, rows []*ent.Campaign) (*Move, error) {
	tcur := "KES"
	if s.budget.Currency != nil {
		if c := s.budget.Currency(ctx, tid); c != "" {
			tcur = strings.ToUpper(c)
		}
	}
	var parts []*runPart
	var started time.Time
	for _, r := range rows {
		ext := externalIDOf(r)
		if ext == "" || r.ConnectedAccountID == nil {
			continue
		}
		acc, bs, err := s.budgetSource(ctx, tid, r.Platform, r.ConnectedAccountID.String())
		if err != nil {
			return nil, err
		}
		cur, err := s.readBudget(ctx, acc, bs, ext)
		if err != nil {
			return nil, err
		}
		if !cur.Active || !cur.SpendKnown || cur.Guided || cur.CapReachedAt != "" {
			return nil, nil // a paused, guided or unread part: judge nothing
		}
		spend, ok := s.toCurrency(ctx, cur.Spent, cur.Currency, tcur)
		if !ok {
			return nil, fmt.Errorf("no exchange rate from %s to %s", cur.Currency, tcur)
		}
		p := &runPart{row: r, acc: acc, bs: bs, ext: ext, cur: cur, spend: spend, results: s.partResults(ctx, tid, r, acc, ext, cur)}
		parts = append(parts, p)
		if st := r.StartDate; st != nil && (started.IsZero() || st.Before(started)) {
			started = *st
		} else if st == nil && (started.IsZero() || r.CreatedAt.Before(started)) {
			started = r.CreatedAt
		}
	}
	if len(parts) < 2 {
		return nil, nil
	}
	ads := make([]adsmanager.AdResult, len(parts))
	for i, p := range parts {
		ads[i] = adsmanager.AdResult{AdID: p.row.ID.String(), Spend: p.spend, Results: p.results}
	}
	losers := adsmanager.OptimiserLosers(ads, s.now().Sub(started), s.minSpend(ctx, tid))
	if len(losers) == 0 {
		return nil, nil
	}
	loser, best := pick(parts, losers[0])
	if loser == nil || best == nil {
		return nil, nil
	}
	return s.move(ctx, tid, loser, best)
}

// pick finds the loser and the part with the best cost per result.
func pick(parts []*runPart, loserID string) (loser, best *runPart) {
	sorted := append([]*runPart{}, parts...)
	sort.SliceStable(sorted, func(i, j int) bool { return cpr(sorted[i]) < cpr(sorted[j]) })
	for _, p := range sorted {
		if p.row.ID.String() == loserID {
			loser = p
		} else if best == nil && p.results > 0 {
			best = p
		}
	}
	return loser, best
}

func cpr(p *runPart) float64 {
	if p.results <= 0 {
		return math.Inf(1)
	}
	return p.spend / float64(p.results)
}

// partResults are the leads MarketFlow linked to the part, or the platform's conversions when it
// counted more (a lead form on the platform, a pixel on the page).
func (s *Service) partResults(ctx context.Context, tid uuid.UUID, r *ent.Campaign, acc *ent.ConnectedAccount, ext string, cur Budget) int64 {
	leads, _ := s.db.Lead.Query().Where(lead.TenantID(tid), lead.CampaignIDEQ(r.ID)).Count(ctx)
	var conv float64
	if src := s.sourceFor(acc); src != nil {
		from := r.CreatedAt
		if r.StartDate != nil {
			from = *r.StartDate
		}
		if days, err := src.Days(ctx, acc, ext, from, s.now()); err == nil {
			for _, d := range days {
				conv += d.Conversions
			}
		}
	}
	return max(int64(leads), int64(math.Floor(conv)))
}

func (s *Service) minSpend(ctx context.Context, tid uuid.UUID) float64 {
	if t, err := s.db.Tenant.Get(ctx, tid); err == nil {
		if v, _ := t.Metadata[minSpendKey].(float64); v > 0 {
			return v
		}
	}
	return defaultMinSpend
}

// toCurrency converts an amount between currencies with treasury's rate (false without one).
func (s *Service) toCurrency(ctx context.Context, amount float64, from, to string) (float64, bool) {
	if strings.EqualFold(from, to) || amount == 0 {
		return amount, true
	}
	r := s.rate()
	if r == nil {
		return 0, false
	}
	k, ok := r(ctx, strings.ToUpper(from), strings.ToUpper(to))
	if !ok {
		return 0, false
	}
	return amount * k, true
}

// moveSize is what a move takes from the loser (its currency) and the change it makes; ok is
// false when the two parts' budgets are not alike (a daily budget and a lifetime one) or there is
// too little to move.
func moveSize(loser, best Budget) (amount float64, lower BudgetChange, ok bool) {
	switch {
	case loser.Mode == ModeDaily && best.Mode == ModeDaily && loser.Can.Daily && best.Can.Daily:
		amount = math.Floor(loser.Daily * rebalanceShare)
		if loser.MinDaily > 0 {
			amount = math.Min(amount, math.Floor(loser.Daily-loser.MinDaily))
		}
		v := loser.Daily - amount
		lower.Daily = &v
	case loser.Mode == ModeTotal && best.Mode == ModeTotal && loser.Can.Cap && best.Can.Cap && loser.Cap > 0 && best.Cap > 0:
		left := loser.Cap - loser.Spent
		amount = math.Floor(left * rebalanceShare)
		// The lowered lifetime budget stays over the platform's floor on the spend (TikTok 105%).
		if floor := loser.Spent * math.Max(loser.SpendFloor, 1); loser.Cap-amount <= floor {
			amount = math.Floor(loser.Cap - floor - 1)
		}
		v := loser.Cap - amount
		lower.Cap = &v
	default:
		return 0, BudgetChange{}, false
	}
	return amount, lower, amount >= 1
}

// move writes one move: the loser's lower first, then the winner's raise (put back when it fails).
func (s *Service) move(ctx context.Context, tid uuid.UUID, loser, best *runPart) (*Move, error) {
	amount, lower, ok := moveSize(loser.cur, best.cur)
	if !ok {
		return nil, nil
	}
	gain, ok := s.toCurrency(ctx, amount, loser.cur.Currency, best.cur.Currency)
	if !ok {
		return nil, fmt.Errorf("no exchange rate from %s to %s", loser.cur.Currency, best.cur.Currency)
	}
	gain = math.Floor(gain)
	if gain < 1 {
		return nil, nil
	}
	var raise BudgetChange
	if lower.Daily != nil {
		v := best.cur.Daily + gain
		raise.Daily = &v
	} else {
		v := best.cur.Cap + gain
		raise.Cap = &v
	}
	if err := s.check(loser.cur, lower); err != nil {
		return nil, err
	}
	if err := s.check(best.cur, raise); err != nil {
		return nil, err
	}
	capAmt, ok := s.runAdsCap(ctx, tid, best.cur.Currency)
	if !ok {
		return nil, fmt.Errorf("the Run ads cap could not be converted to %s", best.cur.Currency)
	}
	if err := withinRunAdsCap(best.cur, raise, capAmt, nil); err != nil {
		return nil, err
	}
	why := fmt.Sprintf("cost per result %s against %s", costText(loser), costText(best))
	from, err := s.applyTitled(ctx, loser.acc, loser.bs, loser.ext, loser.cur, lower, loser.row.Name, "marketflow",
		"Moved to "+platformName(best.cur.Platform)+": "+describe(loser.cur, lower), why)
	if err != nil {
		return nil, err
	}
	to, err := s.applyTitled(ctx, best.acc, best.bs, best.ext, best.cur, raise, best.row.Name, "marketflow",
		"Moved from "+platformName(loser.cur.Platform)+": "+describe(best.cur, raise), why)
	if err != nil {
		// Put the lower back so the run keeps its plan; the failure stays on the card.
		if from.ID != "" {
			if id, perr := uuid.Parse(from.ID); perr == nil {
				if _, uerr := s.BudgetAction(context.WithoutCancel(ctx), tid, id, "undo", "marketflow"); uerr != nil {
					s.logger.Warn("rebalance: lower not put back", zap.String("record", from.ID), zap.Error(uerr))
				}
			}
		}
		return nil, err
	}
	mark, err := metakeys.Set(map[string]any{"rebalanced_at": s.now().UTC().Format(time.RFC3339)})
	if err == nil {
		err = s.db.Campaign.Update().Where(campaign.IDIn(loser.row.ID, best.row.ID)).Modify(mark).Exec(ctx)
	}
	if err != nil {
		s.logger.Warn("rebalance: time not saved", zap.Error(err))
	}
	m := &Move{From: *from, To: *to, FromAmount: amount, ToAmount: gain}
	if s.budget.Moved != nil {
		s.budget.Moved(context.WithoutCancel(ctx), tid, *m)
	}
	return m, nil
}

func costText(p *runPart) string {
	if p.results <= 0 {
		return "no result yet"
	}
	return trimMoney(math.Round(p.spend/float64(p.results))) + " (" + platformName(p.cur.Platform) + ")"
}

// applyTitled writes a change through the card's path (write, hold, read back) and logs it applied
// with Undo, under the given title and a first point saying why.
func (s *Service) applyTitled(ctx context.Context, acc *ent.ConnectedAccount, bs BudgetSource, ext string, cur Budget, ch BudgetChange, name, by, title, why string) (*BudgetRec, error) {
	rec := BudgetRec{Platform: cur.Platform, AccountID: acc.ID.String(), CampaignID: ext, CampaignName: name, Kind: KindBudget,
		Key: KindBudget + ":" + ext + ":" + s.now().UTC().Format("20060102T150405.000"), Title: title,
		Points: append([]string{"Why: " + why}, points(cur, ch)...), Status: RecApplied, By: by, Change: &ch, Prev: prevOf(cur, ch), Currency: cur.Currency}
	p, err := s.write(ctx, acc, bs, ext, cur, ch, by)
	if err != nil {
		rec.Status, rec.Error = RecFailed, safeErr(err)
		s.logRec(ctx, acc, rec)
		return nil, err
	}
	if n := p.note(); n != "" {
		rec.Points = append(rec.Points, n)
	}
	saved := s.logRec(ctx, acc, rec)
	return &saved, nil
}
