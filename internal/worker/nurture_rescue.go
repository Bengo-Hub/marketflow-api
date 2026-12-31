package worker

import (
	"context"
	"math/rand/v2"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
)

// The scheduler clears an enrolment's next step before it sends the step event, and the handler
// sets the next one. When that event is lost (its five deliveries failed, or the worker stopped in
// between) the enrolment stayed active without a next step, for ever. The rescue gives such a step
// back to the scheduler. The send carries the step's idempotency key, so a step that did go out is
// not sent twice.
const (
	nurtureStuckAfter  = 2 * time.Hour // well past the event's last delivery
	nurtureRescueEvery = 10 * time.Minute
	nurtureRescueMax   = 5 // tries of one step, then the enrolment ends as errored, visibly
	// nurtureRescueKey is the enrolment metadata key {"step": n, "times": k}.
	nurtureRescueKey = "rescued"
)

// rescue returns how many stuck enrolments got their step back and how many were given up.
func (s *Scheduler) rescue(ctx context.Context, now time.Time) (back, ended int, err error) {
	rows, err := s.db.NurtureEnrollment.Query().
		Where(
			nurtureenrollment.StatusEQ("active"),
			nurtureenrollment.NextStepAtIsNil(),
			nurtureenrollment.LastStepAtLT(now.Add(-nurtureStuckAfter)),
		).
		Order(ent.Asc(nurtureenrollment.FieldLastStepAt)).Limit(scanPage).All(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range rows {
		// Only while it is still stuck: the handler may finish the step in this moment.
		still := s.db.NurtureEnrollment.Update().
			Where(nurtureenrollment.ID(e.ID), nurtureenrollment.StatusEQ("active"), nurtureenrollment.NextStepAtIsNil())
		times := nurtureRescues(e) + 1
		if times > nurtureRescueMax {
			n, err := still.SetStatus("errored").SetExitReason("errored").SetCompletedAt(now).Save(ctx)
			if err != nil {
				return back, ended, err
			}
			ended += n
			continue
		}
		set, err := metakeys.Set(map[string]any{nurtureRescueKey: map[string]any{"step": e.CurrentStep, "times": times}})
		if err != nil {
			return back, ended, err
		}
		// Spread over some minutes, so an outage does not end in a burst of messages.
		n, err := still.SetNextStepAt(now.Add(rand.N(nurtureRescueEvery))).Modify(set).Save(ctx)
		if err != nil {
			return back, ended, err
		}
		back += n
	}
	return back, ended, nil
}

// nurtureRescues is how often the current step was given back.
func nurtureRescues(e *ent.NurtureEnrollment) int {
	m, _ := e.Metadata[nurtureRescueKey].(map[string]any)
	if step, ok := m["step"].(float64); !ok || int(step) != e.CurrentStep {
		return 0
	}
	n, _ := m["times"].(float64)
	return int(n)
}

func (s *Scheduler) runRescue(ctx context.Context) {
	back, ended, err := s.rescue(ctx, time.Now().UTC())
	if err != nil {
		s.logger.Warn("stuck enrolments not rescued", zap.Error(err))
	}
	if back+ended > 0 {
		s.logger.Warn("stuck enrolments", zap.Int("given_back", back), zap.Int("ended", ended))
	}
}
