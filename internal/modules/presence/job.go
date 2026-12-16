package presence

import (
	"context"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// The daily drift check: one replica a day (a claim per date) reads each connected place of each
// business and records what differs. The number of platform calls per run is the platform setting
// presence.drift.max_calls (default 200); businesses are taken in a random order so a budget that
// runs out does not always miss the same ones. A business with automatic sync on
// (presence.autosync=on, its own or the platform's) and the plan feature
// marketflow_profile_autosync gets every difference pushed and read back, except what was changed
// on the Business Profile itself (Record.autoFields); anyone else only sees the differences and
// pushes them by choice. The Business Profile is then scored and optimised (optimise.go).

// Settings.
const (
	KeyMaxCalls     = "presence.drift.max_calls"
	KeyAutosync     = "presence.autosync"
	FeatureAutosync = "marketflow_profile_autosync"

	defaultMaxCalls = 200
	maxMaxCalls     = 5000
	maxTenants      = 2000
)

// Job runs the daily check.
type Job struct {
	Svc    *Service
	Claim  func(ctx context.Context, key string, ttl time.Duration) bool
	Logger *zap.Logger
}

// Run checks once an hour whether today's run is still to do, until ctx ends.
func (j *Job) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		j.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick runs today's check when this replica takes the day's claim.
func (j *Job) Tick(ctx context.Context) {
	day := j.Svc.now().UTC().Format("2006-01-02")
	if j.Claim != nil && !j.Claim(ctx, "marketflow:presence:drift:"+day, 26*time.Hour) {
		return
	}
	checked, pushed, calls := j.RunOnce(ctx)
	j.log().Info("presence drift check", zap.String("day", day), zap.Int("places", checked), zap.Int("pushed", pushed), zap.Int("calls", calls))
}

// MaxCalls is the platform's call budget per run.
func MaxCalls(ctx context.Context, s *Service) int {
	n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, s.DB, uuid.Nil, KeyMaxCalls)))
	if err != nil || n < 1 {
		return defaultMaxCalls
	}
	return min(n, maxMaxCalls)
}

// RunOnce checks every business that has a place to check, within the budget.
func (j *Job) RunOnce(ctx context.Context) (checked, pushed, calls int) {
	s := j.Svc
	budget := MaxCalls(ctx, s)
	tids, err := j.tenants(ctx)
	if err != nil {
		j.log().Warn("presence drift: tenants not read", zap.Error(err))
		return 0, 0, 0
	}
	rand.Shuffle(len(tids), func(a, b int) { tids[a], tids[b] = tids[b], tids[a] })
	c := &counter{}
	for _, tid := range tids {
		if ctx.Err() != nil || c.n >= budget {
			break
		}
		targets, err := s.Targets(ctx, tid)
		if err != nil {
			continue
		}
		auto := s.autosync(ctx, tid)
		for _, tg := range targets {
			if c.n >= budget {
				break
			}
			if s.remote(tg.Platform) == nil {
				continue // a guide platform has nothing to read here
			}
			rec, err := s.check(ctx, tid, tg.Key, c)
			if err != nil {
				if err == ErrNoIdentity {
					break // auth-api down: try this business tomorrow
				}
				continue
			}
			checked++
			// A push costs a read, a write and a read back.
			if fields := rec.autoFields(); auto && len(fields) > 0 && rec.Error == "" && c.n+3 <= budget {
				if _, err := s.push(ctx, tid, tg.Key, fields, "autosync", c); err == nil {
					pushed++
				}
			}
			if tg.Platform == BusinessProfile && s.Google != nil && rec.Error == "" && c.n+optimiseCalls <= budget {
				if _, err := s.optimise(ctx, tid, Allowed{Sync: auto, Post: s.weeklyPost(ctx, tid)}, c); err != nil {
					j.log().Warn("presence: business profile not optimised", zap.String("tenant", tid.String()), zap.Error(err))
				}
			}
		}
	}
	return checked, pushed, c.n
}

// autosync reports automatic sync: the setting on and the plan feature granted.
func (s *Service) autosync(ctx context.Context, tid uuid.UUID) bool {
	if !strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, s.DB, tid, KeyAutosync)), "on") {
		return false
	}
	return s.Gate != nil && s.Gate(ctx, tid, FeatureAutosync)
}

// tenants are the businesses with a connected place, plus those checked before (a Business
// Profile only business has a drift record from its first check on the page).
func (j *Job) tenants(ctx context.Context) ([]uuid.UUID, error) {
	types := make([]string, 0, len(accountPlatforms))
	for t := range accountPlatforms {
		types = append(types, t)
	}
	var rows []struct {
		TenantID uuid.UUID `json:"tenant_id"`
	}
	if err := j.Svc.DB.ConnectedAccount.Query().Where(connectedaccount.StatusEQ("active"), connectedaccount.AccountTypeIn(types...)).
		Unique(true).Limit(maxTenants).Select(connectedaccount.FieldTenantID).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, r := range rows {
		if !seen[r.TenantID] {
			seen[r.TenantID] = true
			ids = append(ids, r.TenantID)
		}
	}
	more, err := j.Svc.DB.Tenant.Query().Where(func(sel *entsql.Selector) {
		sel.Where(sqljson.HasKey(enttenant.FieldMetadata, sqljson.Path(MetaDrift)))
	}).Limit(maxTenants).IDs(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range more {
		if !seen[id] {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (j *Job) log() *zap.Logger {
	if j.Logger == nil {
		return zap.NewNop()
	}
	return j.Logger
}
