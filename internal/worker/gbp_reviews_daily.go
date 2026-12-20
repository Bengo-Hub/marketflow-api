package worker

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/modules/seo"
	"github.com/bengobox/marketflow-api/internal/modules/tasks"
)

// GBPReviewsDaily is growth plan Phase 6's daily review read (the fallback behind Google's
// new-review pushes, see GBPReviewReceivedHandler): for every tenant that linked its Business Profile, new and changed
// reviews are stored, Vera drafts a reply in the review's language, 4 and 5 stars go out by
// themselves when the plan and the tenant allow it, and 1 to 3 stars open a follow-up for a person.
// One pod runs it a day. When Google has not granted the platform API access, the run stops at the
// first answer that says so and waits for the next day: it is never retried in between.
type GBPReviewsDaily struct {
	db     *ent.Client
	svc    *seo.Reviews
	claim  func(ctx context.Context, key string, ttl time.Duration) bool
	logger *zap.Logger
	nowFn  func() time.Time
	every  time.Duration
}

// NewGBPReviewsDaily wires the job: the tenant's Business Profile connection for the reviews,
// marketflow-ai for the drafts, the task service for follow-ups and subscriptions for the plan.
func NewGBPReviewsDaily(db *ent.Client, keys *encryption.KeyProvider, cfg *Config, hasFeature func(ctx context.Context, tenantID, feature string) bool,
	claim func(ctx context.Context, key string, ttl time.Duration) bool, logger *zap.Logger) *GBPReviewsDaily {
	lg := logger.Named("gbp-reviews")
	taskSvc := tasks.NewService(db, lg)
	follow := func(ctx context.Context, tid uuid.UUID, entityType string, entityID uuid.UUID, title, desc string) (uuid.UUID, error) {
		due := time.Now().Add(24 * time.Hour)
		t, err := taskSvc.Create(ctx, tasks.CreateInput{TenantID: tid, EntityType: entityType, EntityID: entityID,
			Title: title, Description: &desc, DueAt: &due, Priority: "high"})
		if err != nil {
			return uuid.Nil, err
		}
		return t.ID, nil
	}
	svc := &seo.Reviews{DB: db,
		GBP:        gbp.New(db, keys),
		Drafter:    seo.AIDrafter{URL: cfg.API.MarketFlowAIURL, Key: cfg.API.InternalServiceKey, HTTP: &http.Client{Timeout: 40 * time.Second}},
		FollowUp:   follow,
		HasFeature: hasFeature,
		Logger:     lg}
	return &GBPReviewsDaily{db: db, svc: svc, claim: claim, logger: lg, nowFn: time.Now, every: 6 * time.Hour}
}

// Run checks every few hours until ctx ends.
func (j *GBPReviewsDaily) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		j.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (j *GBPReviewsDaily) tick(ctx context.Context) {
	day := j.nowFn().UTC().Format("2006-01-02")
	if j.claim != nil && !j.claim(ctx, "mf:gbp-reviews:"+day, 26*time.Hour) {
		return
	}
	accs, err := j.db.ConnectedAccount.Query().Where(connectedaccount.AccountTypeEQ(seo.AccountBusinessProfile),
		connectedaccount.StatusEQ("active"), connectedaccount.RefreshCiphertextNEQ("")).All(ctx)
	if err != nil {
		j.logger.Error("linked Business Profiles not read", zap.Error(err))
		return
	}
	for _, a := range accs {
		if ctx.Err() != nil {
			return
		}
		res, err := j.svc.SyncTenant(ctx, a)
		if errors.Is(err, seo.ErrWaitingGoogle) {
			j.logger.Info("Business Profile reviews wait for Google access; next try tomorrow")
			return
		}
		if err != nil {
			j.logger.Warn("Business Profile reviews skipped", zap.String("tenant", a.TenantID.String()), zap.Error(err))
			continue
		}
		j.logger.Info("Business Profile reviews read", zap.String("tenant", a.TenantID.String()),
			zap.Int("new", res.New), zap.Int("drafted", res.Drafted), zap.Int("auto_sent", res.AutoSent), zap.Int("follow_ups", res.FollowUps),
			zap.Int("read_again", res.Refreshed), zap.Int("removed", res.Removed))
	}
}
