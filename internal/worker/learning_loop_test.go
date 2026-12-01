package worker

import (
	"errors"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

func TestLearningBackoffDoublesCapsAndGivesUp(t *testing.T) {
	day := 24 * time.Hour
	if w, give := learningBackoff(1, day, 0); give || w != 2*day {
		t.Fatalf("1 failure: %v %v", w, give)
	}
	if w, _ := learningBackoff(2, day, 1); w != 4*day+4*day/10 {
		t.Fatalf("2 failures with full jitter: %v", w)
	}
	if w, _ := learningBackoff(4, day, 1); w != learningMaxWait {
		t.Fatalf("capped: %v", w)
	}
	if _, give := learningBackoff(learningMaxFailures, day, 0); !give {
		t.Fatal("must give up after the last try")
	}
}

func TestLearningLoopGivesUpOnABusiness(t *testing.T) {
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	l := &LearningLoop{Logger: zap.NewNop(), now: func() time.Time { return now }}
	tid := uuid.New()
	for i := 0; i < learningMaxFailures; i++ {
		if !l.due(tid) {
			now = now.Add(learningMaxWait + time.Hour)
		}
		if !l.due(tid) {
			t.Fatalf("try %d not due", i+1)
		}
		l.record(tid, errors.New("boom"), 6*time.Hour)
	}
	now = now.Add(365 * 24 * time.Hour)
	if l.due(tid) {
		t.Fatal("a business past the last try must be left alone")
	}
	other := uuid.New()
	l.record(other, errors.New("boom"), 6*time.Hour)
	l.record(other, nil, 6*time.Hour)
	if !l.due(other) {
		t.Fatal("a success clears the backoff")
	}
}

func TestNextMonday(t *testing.T) {
	loc := time.UTC
	for in, want := range map[string]string{
		"2026-12-01": "2026-12-07", // Tuesday
		"2026-12-07": "2026-12-14", // Monday plans the next week
		"2026-12-06": "2026-12-07", // Sunday
	} {
		d, _ := time.ParseInLocation("2006-01-02", in, loc)
		if got := nextMonday(d.Add(9*time.Hour), loc).Format("2006-01-02"); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestPlannerOffering(t *testing.T) {
	a := &ent.CustomAgent{Metadata: map[string]any{"kind": "ad_autopilot", "autopilot": map[string]any{},
		"autopilot_offerings": []any{map[string]any{"name": "Python", "source_id": "p1"}}}}
	run := &ent.AgentRun{TriggeredBy: "planner", TriggerPayload: map[string]any{"offering_name": "python", "hook": "Code at 10?", "proposal_id": "x"}}
	got := plannerOffering(a, run)
	if got == nil || got["source_id"] != "p1" || got["calendar_hook"] != "Code at 10?" {
		t.Fatalf("got %v", got)
	}
	if a.Metadata["autopilot_offerings"].([]any)[0].(map[string]any)["calendar_hook"] != nil {
		t.Fatal("the agent's own offering must not change")
	}
	run.TriggeredBy = "schedule"
	if plannerOffering(a, run) != nil {
		t.Fatal("only planner runs pick an offering")
	}
}
