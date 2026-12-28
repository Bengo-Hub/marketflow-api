package worker

import (
	"context"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
)

// claimedAtKey is the trace key holding when a run was claimed. started_at is when it was asked for,
// which can be long before when several agents wait their turn.
const claimedAtKey = "claimed_at"

const (
	reaperEvery = 15 * time.Minute
	// runCutOffAfter is when a running run can no longer be alive: past the longest a handler gets.
	runCutOffAfter = consumerStuckAfter + 5*time.Minute
	// runLostAfter is when a run that never started has lost its message: retries take minutes.
	runLostAfter = 24 * time.Hour
	reaperBatch  = 200
)

// AgentRunReaper ends the agent runs that can no longer end by themselves: the worker stopped while
// one ran, or its start message was lost. They would show as running for good, and an owner would
// wait for a result that never comes. They are not started again: a run may already have written to
// the CRM or made a draft.
type AgentRunReaper struct {
	db     *ent.Client
	nowFn  func() time.Time
	logger *zap.Logger
}

func NewAgentRunReaper(db *ent.Client, logger *zap.Logger) *AgentRunReaper {
	return &AgentRunReaper{db: db, nowFn: time.Now, logger: logger.Named("agent-run-reaper")}
}

// Run ticks until ctx ends.
func (r *AgentRunReaper) Run(ctx context.Context) {
	t := time.NewTicker(reaperEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !sharedcache.ClaimPeriod(ctx, "marketflow:agent-run-reaper", reaperEvery) {
				continue
			}
			if n, err := r.reap(ctx); err != nil && ctx.Err() == nil {
				r.logger.Warn("agent run check failed", zap.Error(err))
			} else if n > 0 {
				r.logger.Warn("agent runs that could not finish were ended", zap.Int("runs", n))
			}
		}
	}
}

// reap ends the runs of one pass and returns how many.
func (r *AgentRunReaper) reap(ctx context.Context) (int, error) {
	now := r.nowFn()
	lost, err := r.db.AgentRun.Update().
		Where(agentrun.StatusEQ("pending"), agentrun.StartedAtLT(now.Add(-runLostAfter))).
		SetStatus("failed").SetFinishedAt(now).SetErrorMessage("the run never started; run the agent again").Save(ctx)
	if err != nil {
		return 0, err
	}
	rows, err := r.db.AgentRun.Query().
		Where(agentrun.StatusEQ("running"), agentrun.StartedAtLT(now.Add(-runCutOffAfter))).
		Order(ent.Asc(agentrun.FieldStartedAt)).Limit(reaperBatch).All(ctx)
	if err != nil {
		return lost, err
	}
	n := lost
	for _, run := range rows {
		began := run.StartedAt
		if s, _ := run.Trace[claimedAtKey].(string); s != "" {
			if at, err := time.Parse(time.RFC3339, s); err == nil {
				began = at
			}
		}
		if now.Sub(began) < runCutOffAfter {
			continue
		}
		ended, err := r.db.AgentRun.Update().Where(agentrun.ID(run.ID), agentrun.StatusEQ("running")).
			SetStatus("failed").SetFinishedAt(now).
			SetErrorMessage("the run was cut off when the service restarted; run the agent again").Save(ctx)
		if err != nil {
			return n, err
		}
		n += ended
	}
	return n, nil
}
