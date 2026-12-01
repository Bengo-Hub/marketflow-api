package meetings

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
)

// A meeting moves with its reason kept in its history and its calendar invite moved; a past time,
// a missing reason, a clash and a cancelled meeting are refused; a calendar failure still moves the
// meeting and says the guest was not told (owner, 2026-12-01).
func TestRescheduleMeeting(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testMeetingsPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Resched " + tid.String()).SetSlug("rs-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ScheduledMeeting.Delete().Where(scheduledmeeting.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	base := time.Now().Add(72 * time.Hour).Truncate(time.Minute).UTC()
	m := db.ScheduledMeeting.Create().SetTenantID(tid).SetScheduledAt(base).SetDurationMinutes(30).
		SetGoogleEventID("ev-1").SetGoogleCalendarID("primary").SetAttendeeEmail("guest@example.com").SaveX(ctx)
	other := db.ScheduledMeeting.Create().SetTenantID(tid).SetScheduledAt(base.Add(48 * time.Hour)).SetDurationMinutes(30).SaveX(ctx)

	cal := &fakeCalendar{}
	svc := NewService(db, cal, zap.NewNop())
	to := base.Add(24 * time.Hour)
	res, err := svc.Reschedule(ctx, tid, m.ID, RescheduleInput{StartAt: to, Reason: "Something came up at the office", By: "owner@example.com"})
	if err != nil || !res.ScheduledAt.Equal(to) || res.CalendarWarning != "" {
		t.Fatalf("reschedule: %v %+v", err, res)
	}
	if len(cal.moved) != 1 || !strings.HasSuffix(cal.moved[0], "|Something came up at the office") {
		t.Fatalf("calendar move: %+v", cal.moved)
	}
	hist, _ := res.Metadata["reschedules"].([]any)
	if len(hist) != 1 || hist[0].(map[string]any)["from"] != base.Format(time.RFC3339) || hist[0].(map[string]any)["by"] != "owner@example.com" {
		t.Fatalf("history: %+v", res.Metadata)
	}

	for name, in := range map[string]RescheduleInput{
		"past":   {StartAt: time.Now().Add(-time.Hour), Reason: "too late"},
		"reason": {StartAt: to.Add(time.Hour), Reason: "x"},
		"clash":  {StartAt: other.ScheduledAt.Add(10 * time.Minute), Reason: "collides with another"},
	} {
		if _, err := svc.Reschedule(ctx, tid, m.ID, in); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
	if _, err := svc.Reschedule(ctx, uuid.New(), m.ID, RescheduleInput{StartAt: to.Add(time.Hour), Reason: "other tenant"}); err == nil {
		t.Fatal("another tenant moved the meeting")
	}

	// The calendar refuses: the meeting still moves, with a warning.
	cal.moveErr = errors.New("google down")
	res, err = svc.Reschedule(ctx, tid, m.ID, RescheduleInput{StartAt: to.Add(2 * time.Hour), Reason: "Moving again"})
	if err != nil || res.CalendarWarning == "" || !res.ScheduledAt.Equal(to.Add(2*time.Hour)) {
		t.Fatalf("calendar failure: %v %+v", err, res)
	}

	// A cancelled meeting is not moved.
	db.ScheduledMeeting.UpdateOneID(m.ID).SetStatus(StatusCancelled).ExecX(ctx)
	if _, err := svc.Reschedule(ctx, tid, m.ID, RescheduleInput{StartAt: to.Add(5 * time.Hour), Reason: "after cancel"}); !errors.Is(err, ErrNotReschedulable) {
		t.Fatalf("cancelled: %v", err)
	}
}
