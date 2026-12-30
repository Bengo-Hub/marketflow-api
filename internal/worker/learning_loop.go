package worker

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/bengobox/marketflow-api/internal/platform/turns"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// The learning loop (Sprint 20 #78): on a bounded schedule, one replica per period works out for
// each business with recent ad results which hooks, video types and offerings bring leads and
// sales (learning.Compute, no model call), and stores a few lines the content planner and the
// team read. It then settles the business's research plays from its own ads and posts (plays below).
// Settings are service_config rows, the platform's or a business's own:
const (
	KeyLearning           = "agents.learning"             // "off" stops it (platform or one business)
	KeyLearningInterval   = "agents.learning.interval"    // default 24h, 6h to 7 days
	KeyLearningWindowDays = "agents.learning.window_days" // default 60, 14 to 180
	KeyLearningMinLeads   = "agents.learning.min_leads"   // default 3, 1 to 100
	KeyLearningMaxTenants = "agents.learning.max_tenants" // default 200 a pass, 1 to 2000
)

// Failure backoff per business: the next try waits the interval times 2, 4, 8 ... (with up to 10%
// jitter, at most learningMaxWait), and after learningMaxFailures in a row the business is left
// alone until the worker restarts (logged once), so a broken row never costs a query every pass.
const (
	learningMaxFailures = 5
	learningMaxWait     = 7 * 24 * time.Hour
)

// learningBackoff is the wait after fails failures in a row; giveUp is true past the last try.
func learningBackoff(fails int, every time.Duration, jitter float64) (wait time.Duration, giveUp bool) {
	if fails >= learningMaxFailures {
		return 0, true
	}
	wait = every
	for i := 0; i < fails && wait < learningMaxWait; i++ {
		wait *= 2
	}
	if jitter < 0 {
		jitter = 0
	}
	if jitter > 1 {
		jitter = 1
	}
	wait += time.Duration(float64(wait) * 0.1 * jitter)
	if wait > learningMaxWait {
		wait = learningMaxWait
	}
	return wait, false
}

// LearningLoop runs the learning loop.
type LearningLoop struct {
	DB *ent.Client
	// Claim takes a period's run across replicas (sharedcache.ClaimOnce).
	Claim  func(ctx context.Context, key string, ttl time.Duration) bool
	Logger *zap.Logger
	now    func() time.Time

	mu    sync.Mutex
	fails map[uuid.UUID]int
	next  map[uuid.UUID]time.Time
}

func (l *LearningLoop) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *LearningLoop) interval(ctx context.Context) time.Duration {
	return svcconfig.Duration(ctx, l.DB, uuid.Nil, KeyLearningInterval, 24*time.Hour, 6*time.Hour, 7*24*time.Hour)
}

func (l *LearningLoop) setting(ctx context.Context, tenantID uuid.UUID, key string, fallback, min, max int) int {
	var n int
	if _, err := fmt.Sscan(svcconfig.Value(ctx, l.DB, tenantID, key), &n); err == nil && n >= min && n <= max {
		return n
	}
	return fallback
}

func (l *LearningLoop) off(ctx context.Context, tenantID uuid.UUID) bool {
	return strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, l.DB, tenantID, KeyLearning)), "off")
}

// Run looks every hour whether a new period has begun (Tick runs once a period) until ctx ends. A
// wait of a whole interval would count from the worker's start, so each restart moved the nightly
// pass to that hour of the day.
func (l *LearningLoop) Run(ctx context.Context) {
	for {
		l.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(l.interval(ctx), time.Hour)):
		}
	}
}

// Tick is one pass (one replica per period).
func (l *LearningLoop) Tick(ctx context.Context) {
	if l.off(ctx, uuid.Nil) {
		return
	}
	every := l.interval(ctx)
	period := l.clock().UTC().Unix() / int64(every.Seconds())
	if l.Claim != nil && !l.Claim(ctx, fmt.Sprintf("marketflow:learning-loop:%d", period), every) {
		return
	}
	window := l.setting(ctx, uuid.Nil, KeyLearningWindowDays, 60, 14, 180)
	since := l.clock().UTC().AddDate(0, 0, -window)
	var rows []struct {
		TenantID uuid.UUID `json:"tenant_id"`
	}
	if err := l.DB.AdMetrics.Query().Where(admetrics.DateGTE(since)).Unique(true).
		Order(ent.Asc(admetrics.FieldTenantID)).
		Select(admetrics.FieldTenantID).Scan(ctx, &rows); err != nil {
		l.Logger.Warn("learning loop: businesses", zap.Error(err))
		return
	}
	// More businesses than one pass takes go in turns, so none is left out for good.
	for _, r := range turns.Take(rows, period, l.setting(ctx, uuid.Nil, KeyLearningMaxTenants, 200, 1, 2000)) {
		if ctx.Err() != nil {
			return
		}
		l.one(ctx, r.TenantID, every)
	}
	l.plays(ctx)
}

// playPostAge is how old a post must be before its figures count: most of what a post gets comes in
// its first days.
const playPostAge = 3 * 24 * time.Hour

// plays brings every business's research plays up to date with what its own ads and posts did
// (marketingos.JudgePlays). A business that failed is simply tried again the next day.
func (l *LearningLoop) plays(ctx context.Context) {
	var after uuid.UUID
	for {
		ids, err := l.DB.Tenant.Query().
			Where(tenant.IDGT(after), func(s *entsql.Selector) {
				s.Where(entsql.Or(
					sqljson.HasKey(tenant.FieldMetadata, sqljson.Path(marketingos.PlaysKey)),
					sqljson.HasKey(tenant.FieldMetadata, sqljson.Path(marketingos.CompetitorScanKey))))
			}).
			Order(ent.Asc(tenant.FieldID)).Limit(scanPage).IDs(ctx)
		if err != nil {
			l.Logger.Warn("learning loop: businesses with research", zap.Error(err))
			return
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			if l.off(ctx, id) {
				continue
			}
			if err := l.playsOf(ctx, id); err != nil {
				l.Logger.Warn("learning loop: plays", zap.String("tenant", id.String()), zap.Error(err))
			}
		}
		if len(ids) < scanPage {
			return
		}
		after = ids[len(ids)-1]
	}
}

func (l *LearningLoop) playsOf(ctx context.Context, tenantID uuid.UUID) error {
	now := l.clock().UTC()
	since := now.AddDate(0, 0, -l.setting(ctx, tenantID, KeyLearningWindowDays, 60, 14, 180))
	ev := marketingos.PlayEvidence{MinResults: l.setting(ctx, tenantID, KeyLearningMinLeads, 3, 1, 100)}
	var err error
	if ev.Versions, err = learning.PlayVersions(ctx, l.DB, tenantID, since); err != nil {
		return err
	}
	if len(ev.Versions) > 0 { // nothing follows a play yet: no results to read
		if ev.Ads, err = learning.AdResults(ctx, l.DB, tenantID, since); err != nil {
			return err
		}
		if ev.Posts, err = learning.PostResults(ctx, l.DB, tenantID, since, now.Add(-playPostAge)); err != nil {
			return err
		}
	}
	return marketingos.UpdatePlays(ctx, l.DB, tenantID, func(meta map[string]any, plays []marketingos.Play) ([]marketingos.Play, error) {
		if len(plays) == 0 { // the research was done before there were plays
			plays = marketingos.BuildPlays(nil, meta, now)
		}
		return marketingos.JudgePlays(plays, ev, now), nil
	})
}

// one computes and stores one business's results, with the failure backoff.
func (l *LearningLoop) one(ctx context.Context, tenantID uuid.UUID, every time.Duration) {
	if !l.due(tenantID) || l.off(ctx, tenantID) {
		return
	}
	window := l.setting(ctx, tenantID, KeyLearningWindowDays, 60, 14, 180)
	minLeads := l.setting(ctx, tenantID, KeyLearningMinLeads, 3, 1, 100)
	now := l.clock()
	res, err := learning.Compute(ctx, l.DB, tenantID, window, minLeads, now)
	if err == nil {
		// The business's own ads that held viewers or brought results cheapest (Phase 4).
		res.Winners, err = learning.OwnWinners(ctx, l.DB, tenantID, now.UTC().AddDate(0, 0, -window))
	}
	if err == nil {
		err = learning.Save(ctx, l.DB, tenantID, res)
	}
	l.record(tenantID, err, every)
}

// due reports whether the business may be tried now.
func (l *LearningLoop) due(tenantID uuid.UUID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails[tenantID] >= learningMaxFailures {
		return false
	}
	return !l.clock().Before(l.next[tenantID])
}

// record keeps the failure count and the next try.
func (l *LearningLoop) record(tenantID uuid.UUID, err error, every time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails == nil {
		l.fails, l.next = map[uuid.UUID]int{}, map[uuid.UUID]time.Time{}
	}
	if err == nil {
		delete(l.fails, tenantID)
		delete(l.next, tenantID)
		return
	}
	l.fails[tenantID]++
	wait, giveUp := learningBackoff(l.fails[tenantID], every, rand.Float64())
	if giveUp {
		l.Logger.Warn("learning loop: giving up on a business until the worker restarts", zap.String("tenant", tenantID.String()), zap.Error(err))
		return
	}
	l.next[tenantID] = l.clock().Add(wait)
	l.Logger.Info("learning loop: business failed, trying later", zap.String("tenant", tenantID.String()),
		zap.Duration("wait", wait), zap.Error(err))
}
