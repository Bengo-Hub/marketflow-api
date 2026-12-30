package adcampaigns

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/bengobox/marketflow-api/internal/platform/turns"
)

// The budget guard (owner 2026-12-01, plan section O): where MarketFlow holds a campaign's total
// limit or an end earlier than the platform's (budget.go Hold), the worker checks the spend and the
// clock every interval. It keeps the daily budget within what is left of the limit (throttle.go),
// and pauses the campaign once the limit or the end is reached, or once what is left is too little
// for even the platform's lowest daily budget, with a notice to the approving users. A campaign
// near its limit (Hold.Near) is checked every near interval and skips the wait after failures;
// the rest are checked every interval. One replica runs each period (Claim), a campaign whose
// platform read or pause fails waits 2, 4, 8... intervals with some jitter (at most 6 hours), and
// a run checks at most max_campaigns holds near their limit and as many of the rest; when there are
// more, they take turns. A campaign already paused at its limit is only paused
// again if someone switched it back on without raising the limit; the notice goes once.

// Service config keys (platform row, tenant row over it for the on switch).
const (
	KeyGuard         = "ads.budget_guard"               // on (default) or off
	KeyGuardInterval = "ads.budget_guard.interval"      // default 30m, 10m to 6h
	KeyGuardNear     = "ads.budget_guard.near_interval" // default 10m, 2m to 30m, never above interval
	KeyGuardMax      = "ads.budget_guard.max_campaigns" // per run and kind (near, rest), default 100
)

// Guard runs the budget guard.
type Guard struct {
	Svc *Service
	// Claim takes a period's run across replicas (sharedcache.ClaimOnce).
	Claim  func(ctx context.Context, key string, ttl time.Duration) bool
	Logger *zap.Logger
}

// maxGuardWait bounds the wait after failures.
const maxGuardWait = 6 * time.Hour

func (g *Guard) interval(ctx context.Context) time.Duration {
	return svcconfig.Duration(ctx, g.Svc.db, uuid.Nil, KeyGuardInterval, 30*time.Minute, 10*time.Minute, 6*time.Hour)
}

func (g *Guard) nearInterval(ctx context.Context, every time.Duration) time.Duration {
	return min(every, svcconfig.Duration(ctx, g.Svc.db, uuid.Nil, KeyGuardNear, 10*time.Minute, 2*time.Minute, 30*time.Minute))
}

// Run checks every near interval until ctx ends.
func (g *Guard) Run(ctx context.Context) {
	for {
		g.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(g.nearInterval(ctx, g.interval(ctx))):
		}
	}
}

// Tick is one run (one replica per period): the campaigns near their limit always, the rest once
// an interval.
func (g *Guard) Tick(ctx context.Context) {
	db := g.Svc.db
	if strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, uuid.Nil, KeyGuard)), "off") {
		return
	}
	every := g.interval(ctx)
	near := g.nearInterval(ctx, every)
	now := g.Svc.now().UTC().Unix()
	if g.Claim != nil && !g.Claim(ctx, fmt.Sprintf("marketflow:ads-budget-guard-near:%d", now/int64(near.Seconds())), near) {
		return
	}
	period := now / int64(every.Seconds())
	full := g.Claim == nil || g.Claim(ctx, fmt.Sprintf("marketflow:ads-budget-guard:%d", period), every)
	g.checkHolds(ctx, every, full, now/int64(near.Seconds()), period)
	if !full {
		return
	}
	// Budget moves between a Run ads plan's Google and TikTok parts read every part live, so they
	// run at most every rebalanceTick, under their own claim (rebalance.go).
	slot := g.Svc.now().UTC().Unix() / int64(rebalanceTick.Seconds())
	if g.Claim == nil || g.Claim(ctx, fmt.Sprintf("marketflow:ads-rebalance:%d", slot), rebalanceTick) {
		g.rebalanceRuns(ctx)
	}
}

// checkHolds checks the campaigns MarketFlow holds a limit or end for: those near their limit, and
// on a full run the rest too. nearTurn and turn count the runs of each kind (turns.Take).
func (g *Guard) checkHolds(ctx context.Context, every time.Duration, full bool, nearTurn, turn int64) {
	limit := svcconfig.Int(ctx, g.Svc.db, uuid.Nil, KeyGuardMax, 100, 1, 1000)
	near, rest, err := g.held(ctx)
	if err != nil {
		g.Logger.Warn("budget guard: accounts", zap.Error(err))
		return
	}
	if len(near) > limit || len(rest) > limit {
		g.Logger.Warn("budget guard: more campaigns than one run checks, they take turns; raise "+KeyGuardMax,
			zap.Int("near", len(near)), zap.Int("rest", len(rest)), zap.Int("limit", limit))
	}
	list := turns.Take(near, nearTurn, limit)
	if full {
		list = slices.Concat(list, turns.Take(rest, turn, limit))
	}
	for _, c := range list {
		if ctx.Err() != nil {
			return
		}
		if !c.hold.Near && g.waiting(c.hold) && !g.reconnected(c.acc, every) {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		g.check(cctx, c.acc, c.ext, c.hold, every)
		cancel()
	}
}

// heldCampaign is one campaign MarketFlow holds a limit or end for.
type heldCampaign struct {
	acc  *ent.ConnectedAccount
	ext  string
	hold Hold
}

// held lists every campaign with a hold in a fixed order, those near their limit apart. Only
// accounts with a hold are read, page by page.
func (g *Guard) held(ctx context.Context) (near, rest []heldCampaign, err error) {
	db := g.Svc.db
	types := make([]string, 0, len(g.Svc.sources))
	for _, src := range g.Svc.sources {
		types = append(types, src.AccountType())
	}
	off := map[uuid.UUID]bool{}
	const page = 200
	var after uuid.UUID
	for {
		accs, err := db.ConnectedAccount.Query().Where(connectedaccount.AccountTypeIn(types...), connectedaccount.StatusNEQ("revoked"),
			connectedaccount.IDGT(after), hasHold).
			Order(ent.Asc(connectedaccount.FieldID)).Limit(page).All(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, acc := range accs {
			if _, known := off[acc.TenantID]; !known {
				off[acc.TenantID] = strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, acc.TenantID, KeyGuard)), "off")
			}
			if off[acc.TenantID] {
				continue
			}
			for _, ext := range holdsOf(acc) {
				switch c := (heldCampaign{acc: acc, ext: ext, hold: holdOf(acc, ext)}); {
				case c.hold.empty():
				case c.hold.Near:
					near = append(near, c)
				default:
					rest = append(rest, c)
				}
			}
		}
		if len(accs) < page {
			return near, rest, nil
		}
		after = accs[len(accs)-1].ID
	}
}

// hasHold keeps the accounts whose metadata names a hold.
func hasHold(s *entsql.Selector) {
	s.Where(entsql.P(func(b *entsql.Builder) {
		b.WriteString(s.C(connectedaccount.FieldMetadata) + "::text LIKE ")
		b.Arg(`%"` + HoldPrefix + `%`)
	}))
}

// holdsOf lists an account's campaigns with a hold, in a fixed order.
func holdsOf(acc *ent.ConnectedAccount) []string {
	var out []string
	for k, v := range acc.Metadata {
		if strings.HasPrefix(k, HoldPrefix) && v != nil {
			out = append(out, strings.TrimPrefix(k, HoldPrefix))
		}
	}
	sort.Strings(out)
	return out
}

func (g *Guard) waiting(h Hold) bool {
	t, err := time.Parse(time.RFC3339, h.NextAt)
	return err == nil && g.Svc.now().Before(t)
}

// reconnected reports an account connected again within the last interval: the waits its holds
// collected were for the old sign-in, and money may have been spent unseen meanwhile.
func (g *Guard) reconnected(acc *ent.ConnectedAccount, every time.Duration) bool {
	s, _ := acc.Metadata["connected_at"].(string)
	t, err := time.Parse(time.RFC3339, s)
	return err == nil && g.Svc.now().Sub(t) < every
}

// due says why a held campaign must stop now ("" when it may run).
func due(h Hold, b Budget, now time.Time) string {
	if h.EndAt != "" {
		if t, err := time.Parse(time.RFC3339, h.EndAt); err == nil && !now.Before(t) {
			return "end"
		}
	}
	if h.Cap > 0 && b.SpendKnown && b.Spent >= h.Cap-0.005 {
		return "cap"
	}
	return ""
}

// check reads one held campaign, keeps its daily budget within the limit and pauses it when its
// limit or end is reached.
func (g *Guard) check(ctx context.Context, acc *ent.ConnectedAccount, ext string, h Hold, every time.Duration) {
	s := g.Svc
	bs, ok := s.sourceFor(acc).(BudgetSource)
	if !ok {
		return
	}
	b, err := s.readBudget(ctx, acc, bs, ext)
	if err != nil {
		g.failed(ctx, acc, ext, h, every, err)
		return
	}
	if why := due(h, b, s.now()); why != "" {
		if err := s.pauseHeld(ctx, acc, ext, b, why, throttlePlan{}); err != nil {
			g.failed(ctx, acc, ext, h, every, err)
		}
		return
	}
	p, err := s.write(ctx, acc, bs, ext, b, BudgetChange{}, "MarketFlow")
	if err != nil {
		if p.On && !p.Pause && p.Daily < b.Daily-0.005 {
			// The daily budget could not be lowered, so the limit can no longer be kept: pause.
			g.Logger.Warn("budget guard: throttle failed, pausing", zap.String("campaign", ext), zap.Error(err))
			p.Pause, p.Remaining = true, math.Round((h.Cap-b.Spent)*100)/100
			if perr := s.pauseHeld(ctx, acc, ext, b, "throttle_failed", p); perr == nil {
				return
			}
		}
		g.failed(ctx, acc, ext, holdOf(s.reload(ctx, acc), ext), every, err)
		return
	}
	h = holdOf(s.reload(ctx, acc), ext)
	if p.Wrote {
		s.logRec(ctx, acc, s.throttleRec(acc, ext, b, h, p))
	}
	if h.Failures > 0 {
		h.Failures, h.NextAt, h.LastError = 0, "", ""
		_ = patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): h})
	}
}

// pauseHeld pauses a held campaign because why ("cap", "end", "near" or "throttle_failed"; p is
// the throttle's plan for the last two), records it and tells the approving users once.
func (s *Service) pauseHeld(ctx context.Context, acc *ent.ConnectedAccount, ext string, b Budget, why string, p throttlePlan) error {
	h := holdOf(s.reload(ctx, acc), ext)
	if !b.Active {
		if h.ReachedAt == "" { // paused by someone else first: nothing to stop, no notice
			h.ReachedAt = s.now().UTC().Format(time.RFC3339)
			return patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): h})
		}
		return nil
	}
	if err := s.SetActive(ctx, acc.TenantID, b.Platform, acc.ID.String(), ext, false); err != nil {
		return err
	}
	first := h.ReachedAt == ""
	h.ReachedAt, h.Failures, h.NextAt, h.LastError = s.now().UTC().Format(time.RFC3339), 0, "", ""
	if err := patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): h}); err != nil {
		s.logger.Warn("budget guard: hold not saved", zap.String("campaign", ext), zap.Error(err))
	}
	if !first {
		s.logger.Info("budget guard: paused again (switched on without a new limit)", zap.String("campaign", ext))
		return nil
	}
	cur := firstNonEmpty(b.Currency, h.Currency)
	m := func(v float64) string { return cur + " " + trimMoney(v) }
	rec := BudgetRec{Platform: b.Platform, AccountID: acc.ID.String(), CampaignID: ext, Kind: KindBudgetReached,
		Key: KindBudgetReached + ":" + ext + ":" + s.now().UTC().Format("20060102T150405"), Status: RecApplied, By: "MarketFlow", Currency: cur}
	raise := "Raise the limit on this page to run it again (it needs approval)"
	switch why {
	case "cap":
		rec.Title = "Paused at your total limit"
		rec.Points = []string{fmt.Sprintf("Spent %s of the %s limit", m(b.Spent), m(h.Cap)), raise}
	case "near":
		rec.Title = "Paused near your total limit"
		rec.Points = []string{fmt.Sprintf("Spent %s of the %s limit, so %s is left", m(b.Spent), m(h.Cap), m(p.Remaining)), p.note(), raise}
	case "throttle_failed":
		rec.Title = "Paused near your total limit"
		rec.Points = []string{fmt.Sprintf("Spent %s of the %s limit", m(b.Spent), m(h.Cap)),
			"MarketFlow could not lower the daily budget to keep the spend within the limit, so it paused the campaign", raise}
	default:
		rec.Title = "Paused at your end date"
		rec.Points = []string{"The last day was " + h.EndDate, "Choose a later end date on this page to run it again (it needs approval)"}
	}
	saved := s.logRec(ctx, acc, rec)
	if s.budget.Reached != nil {
		s.budget.Reached(ctx, acc.TenantID, saved)
	}
	return nil
}

// failed waits about 2, 4, 8... intervals (give or take 15%, at most maxGuardWait) before the
// next check of the campaign.
func (g *Guard) failed(ctx context.Context, acc *ent.ConnectedAccount, ext string, h Hold, every time.Duration, err error) {
	h.Failures++
	wait := math.Min(float64(every)*math.Pow(2, float64(h.Failures)), float64(maxGuardWait))
	wait = math.Min(wait*(0.85+0.3*rand.Float64()), float64(maxGuardWait))
	h.NextAt, h.LastError = g.Svc.now().Add(time.Duration(wait)).UTC().Format(time.RFC3339), safeErr(err)
	if perr := patchMetadata(ctx, g.Svc.db, acc.ID, map[string]any{holdKey(ext): h}); perr != nil {
		g.Logger.Warn("budget guard: hold not saved", zap.String("campaign", ext), zap.Error(perr))
	}
	g.Logger.Warn("budget guard: check failed", zap.String("account", acc.ID.String()), zap.String("campaign", ext),
		zap.Int("failures", h.Failures), zap.Error(err))
}
