package worker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
)

// A step whose event was lost goes back to the scheduler, a bounded number of times. Steps still
// under way, planned or finished are left alone.
func TestStuckEnrolmentsAreRescued(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "rescue")
	t.Cleanup(func() {
		_, _ = db.NurtureEnrollment.Delete().Where(nurtureenrollment.TenantID(tid)).Exec(ctx)
		_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(tid)).Exec(ctx)
	})
	seq := db.NurtureSequence.Create().SetTenantID(tid).SetName("Follow up").SetTriggerEvent("manual").
		SetActive(true).SetSteps([]map[string]any{{"channel": "email"}, {"channel": "email"}, {"channel": "email"}}).SaveX(ctx)
	// Older than anything else in the shared test database, so these rows come first.
	now := time.Date(2001, 1, 10, 12, 0, 0, 0, time.UTC)
	add := func(status string, step int, last time.Duration, next *time.Time, meta map[string]any) uuid.UUID {
		return db.NurtureEnrollment.Create().SetTenantID(tid).SetSequenceID(seq.ID).SetStatus(status).SetCurrentStep(step).
			SetLastStepAt(now.Add(-last)).SetNillableNextStepAt(next).SetMetadata(meta).SaveX(ctx).ID
	}
	planned := now.Add(time.Hour)
	stuck := add("active", 1, 3*time.Hour, nil, map[string]any{"source": "form"})
	underWay := add("active", 1, time.Minute, nil, map[string]any{})
	waits := add("active", 1, 3*time.Hour, &planned, map[string]any{})
	over := add("completed", 3, 3*time.Hour, nil, map[string]any{})
	tooOften := add("active", 1, 3*time.Hour, nil, map[string]any{nurtureRescueKey: map[string]any{"step": 1, "times": nurtureRescueMax}})
	earlier := add("active", 2, 3*time.Hour, nil, map[string]any{nurtureRescueKey: map[string]any{"step": 1, "times": nurtureRescueMax}})

	s := &Scheduler{db: db, logger: zap.NewNop()}
	back, ended, err := s.rescue(ctx, now)
	if err != nil || back != 2 || ended != 1 {
		t.Fatalf("given back %d, ended %d: %v", back, ended, err)
	}
	get := func(id uuid.UUID) *ent.NurtureEnrollment { return db.NurtureEnrollment.GetX(ctx, id) }
	for _, id := range []uuid.UUID{stuck, earlier} {
		e := get(id)
		if e.NextStepAt == nil || e.NextStepAt.Before(now) || e.NextStepAt.After(now.Add(nurtureRescueEvery)) || nurtureRescues(e) != 1 {
			t.Errorf("not given back once: %v %v", e.NextStepAt, e.Metadata)
		}
	}
	if get(stuck).Metadata["source"] != "form" {
		t.Error("the enrolment lost its notes")
	}
	if e := get(underWay); e.NextStepAt != nil || nurtureRescues(e) != 0 {
		t.Error("a step under way was touched")
	}
	if e := get(waits); !e.NextStepAt.Equal(planned) {
		t.Error("a planned step was moved")
	}
	if get(over).Status != "completed" || get(tooOften).Status != "errored" {
		t.Errorf("finished %s, too often %s", get(over).Status, get(tooOften).Status)
	}
}

// First messages to quiet leads go out in the business's working hours, spread over them.
func TestWorkingMoment(t *testing.T) {
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Skip(err)
	}
	for _, c := range []struct {
		name     string
		now      time.Time
		day      int
		earliest int
	}{
		{"at night", time.Date(2026, 12, 30, 3, 0, 0, 0, nairobi), 30, 9},
		{"in the day", time.Date(2026, 12, 30, 13, 0, 0, 0, nairobi), 30, 13},
		{"near the end", time.Date(2026, 12, 30, 16, 30, 0, 0, nairobi), 31, 9},
		{"in the evening", time.Date(2026, 12, 30, 22, 0, 0, 0, nairobi), 31, 9},
	} {
		seen := map[int]bool{}
		for range 200 {
			got := workingMoment(c.now.UTC(), nairobi, 9, 17).In(nairobi)
			if got.Day() != c.day || got.Hour() < c.earliest || got.Hour() >= 17 {
				t.Fatalf("%s: %s", c.name, got)
			}
			seen[got.Hour()] = true
		}
		if len(seen) < 3 {
			t.Errorf("%s: not spread, only the hours %v", c.name, seen)
		}
	}
}
