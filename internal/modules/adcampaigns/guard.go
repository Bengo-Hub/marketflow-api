package adcampaigns

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// The budget guard (owner 2026-12-01, plan section O): where MarketFlow holds a campaign's total
// limit or an end earlier than the platform's (budget.go Hold), the worker checks the spend and the
// clock every interval and pauses the campaign once either is reached, with a notice to the
// approving users. One replica runs each period (Claim), a campaign whose platform read or pause
// fails waits 2, 4, 8... intervals (at most 6 hours), and a run checks at most max_campaigns holds.
// A campaign already paused at its limit is only paused again if someone switched it back on
// without raising the limit; the notice goes once.

// Service config keys (platform row, tenant row over it for the on switch).
const (
	KeyGuard         = "ads.budget_guard"               // on (default) or off
	KeyGuardInterval = "ads.budget_guard.interval"      // default 30m, 10m to 6h
	KeyGuardMax      = "ads.budget_guard.max_campaigns" // per run, default 100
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

// Run checks every interval until ctx ends.
func (g *Guard) Run(ctx context.Context) {
	for {
		every := g.interval(ctx)
		g.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Tick is one run (one replica per period).
func (g *Guard) Tick(ctx context.Context) {
	db := g.Svc.db
	if strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, uuid.Nil, KeyGuard)), "off") {
		return
	}
	every := g.interval(ctx)
	period := g.Svc.now().UTC().Unix() / int64(every.Seconds())
	if g.Claim != nil && !g.Claim(ctx, fmt.Sprintf("marketflow:ads-budget-guard:%d", period), every) {
		return
	}
	g.checkHolds(ctx, every)
	// Budget moves between a Run ads plan's Google and TikTok parts read every part live, so they
	// run at most every rebalanceTick, under their own claim (rebalance.go).
	slot := g.Svc.now().UTC().Unix() / int64(rebalanceTick.Seconds())
	if g.Claim == nil || g.Claim(ctx, fmt.Sprintf("marketflow:ads-rebalance:%d", slot), rebalanceTick) {
		g.rebalanceRuns(ctx)
	}
}

// checkHolds checks the campaigns MarketFlow holds a limit or end for.
func (g *Guard) checkHolds(ctx context.Context, every time.Duration) {
	db := g.Svc.db
	limit := 100
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, db, uuid.Nil, KeyGuardMax))); err == nil && n >= 1 && n <= 1000 {
		limit = n
	}
	types := make([]string, 0, len(g.Svc.sources))
	for _, src := range g.Svc.sources {
		types = append(types, src.AccountType())
	}
	accs, err := db.ConnectedAccount.Query().Where(connectedaccount.AccountTypeIn(types...), connectedaccount.StatusNEQ("revoked")).
		Order(ent.Asc(connectedaccount.FieldID)).Limit(1000).All(ctx)
	if err != nil {
		g.Logger.Warn("budget guard: accounts", zap.Error(err))
		return
	}
	checked := 0
	for _, acc := range accs {
		for _, ext := range holdsOf(acc) {
			if checked >= limit || ctx.Err() != nil {
				return
			}
			if strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, acc.TenantID, KeyGuard)), "off") {
				break
			}
			h := holdOf(acc, ext)
			if h.empty() || g.waiting(h) {
				continue
			}
			checked++
			cctx, cancel := context.WithTimeout(ctx, time.Minute)
			g.check(cctx, acc, ext, h, every)
			cancel()
		}
	}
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

// check reads one held campaign and pauses it when its limit or end is reached.
func (g *Guard) check(ctx context.Context, acc *ent.ConnectedAccount, ext string, h Hold, every time.Duration) {
	s := g.Svc
	src := s.sourceFor(acc)
	bs, ok := src.(BudgetSource)
	if !ok {
		return
	}
	b, err := bs.ReadBudget(ctx, acc, ext)
	if err != nil {
		g.failed(ctx, acc, ext, h, every, err)
		return
	}
	why := due(h, b, s.now())
	if why == "" {
		if h.Failures > 0 {
			h.Failures, h.NextAt, h.LastError = 0, "", ""
			_ = patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): h})
		}
		return
	}
	if !b.Active {
		if h.ReachedAt == "" { // paused by someone else first: nothing to stop, no notice
			h.ReachedAt = s.now().UTC().Format(time.RFC3339)
			_ = patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): h})
		}
		return
	}
	if err := s.SetActive(ctx, acc.TenantID, src.Platform(), acc.ID.String(), ext, false); err != nil {
		g.failed(ctx, acc, ext, h, every, err)
		return
	}
	first := h.ReachedAt == ""
	h.ReachedAt, h.Failures, h.NextAt, h.LastError = s.now().UTC().Format(time.RFC3339), 0, "", ""
	if err := patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): h}); err != nil {
		g.Logger.Warn("budget guard: hold not saved", zap.String("campaign", ext), zap.Error(err))
	}
	if !first {
		g.Logger.Info("budget guard: paused again (switched on without a new limit)", zap.String("campaign", ext))
		return
	}
	cur := firstNonEmpty(b.Currency, h.Currency)
	rec := BudgetRec{Platform: src.Platform(), AccountID: acc.ID.String(), CampaignID: ext, Kind: KindBudgetReached,
		Key: KindBudgetReached + ":" + ext + ":" + s.now().UTC().Format("20060102T150405"), Status: RecApplied, By: "MarketFlow", Currency: cur}
	if why == "cap" {
		rec.Title = "Paused at your total limit"
		rec.Points = []string{fmt.Sprintf("Spent %s %s of the %s %s limit", cur, trimMoney(b.Spent), cur, trimMoney(h.Cap)),
			"Raise the limit on this page to run it again (it needs approval)"}
	} else {
		rec.Title = "Paused at your end date"
		rec.Points = []string{"The last day was " + h.EndDate, "Choose a later end date on this page to run it again (it needs approval)"}
	}
	saved := s.logRec(ctx, acc, rec)
	if s.budget.Reached != nil {
		s.budget.Reached(ctx, acc.TenantID, saved)
	}
}

// failed waits 2, 4, 8... intervals before the next check of the campaign.
func (g *Guard) failed(ctx context.Context, acc *ent.ConnectedAccount, ext string, h Hold, every time.Duration, err error) {
	h.Failures++
	wait := time.Duration(math.Min(float64(every)*math.Pow(2, float64(h.Failures)), float64(maxGuardWait)))
	h.NextAt, h.LastError = g.Svc.now().Add(wait).UTC().Format(time.RFC3339), safeErr(err)
	if perr := patchMetadata(ctx, g.Svc.db, acc.ID, map[string]any{holdKey(ext): h}); perr != nil {
		g.Logger.Warn("budget guard: hold not saved", zap.String("campaign", ext), zap.Error(perr))
	}
	g.Logger.Warn("budget guard: check failed", zap.String("account", acc.ID.String()), zap.String("campaign", ext),
		zap.Int("failures", h.Failures), zap.Error(err))
}
