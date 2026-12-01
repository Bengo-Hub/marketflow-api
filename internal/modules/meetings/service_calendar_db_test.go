package meetings

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
)

// fakeCalendar records what the service asked of the calendar.
type fakeCalendar struct {
	cancelled []bool // each SetCancelled call
	removed   []bool // each Remove call's notify
	synced    int
	setErr    error
	removeErr error
	moved     []string // each Move call: new start | reason
	moveErr   error
}

func (f *fakeCalendar) Sync(context.Context, *ent.ScheduledMeeting) (*SyncResult, error) {
	f.synced++
	return &SyncResult{EventID: "ev-new", CalendarID: "primary", HTMLLink: "https://calendar.example/ev-new"}, nil
}

func (f *fakeCalendar) SetCancelled(_ context.Context, _ *ent.ScheduledMeeting, c bool) error {
	f.cancelled = append(f.cancelled, c)
	return f.setErr
}

func (f *fakeCalendar) Remove(_ context.Context, _ *ent.ScheduledMeeting, notify bool) error {
	f.removed = append(f.removed, notify)
	return f.removeErr
}

func (f *fakeCalendar) Move(_ context.Context, m *ent.ScheduledMeeting, reason string) error {
	f.moved = append(f.moved, m.ScheduledAt.UTC().Format(time.RFC3339)+"|"+reason)
	return f.moveErr
}

// Cancel, restore and delete follow through to the meeting's Google Calendar event.
func TestMeetingCalendarFollowsStatus(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("Cal " + tid.String()).SetSlug("cal-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ScheduledMeeting.Delete().Where(scheduledmeeting.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	// Each meeting gets its own day, so they never overlap (restore checks the time is free).
	day := 0
	newMeeting := func() *ent.ScheduledMeeting {
		day++
		return db.ScheduledMeeting.Create().SetTenantID(tid).SetScheduledAt(time.Now().Add(time.Duration(48+24*day) * time.Hour)).
			SetGoogleEventID("ev-1").SetGoogleCalendarID("primary").SetAttendeeEmail("guest@example.com").SaveX(ctx)
	}
	status := func(s string) UpdateInput { return UpdateInput{Status: &s} }

	t.Run("cancel then restore", func(t *testing.T) {
		cal := &fakeCalendar{}
		svc := NewService(db, cal, zap.NewNop())
		m := newMeeting()
		res, err := svc.Update(ctx, tid, m.ID, status(StatusCancelled))
		if err != nil || res.Status != StatusCancelled || res.CalendarWarning != "" {
			t.Fatalf("cancel: %v %+v", err, res)
		}
		res, err = svc.Update(ctx, tid, m.ID, status(StatusScheduled))
		if err != nil || res.Status != StatusScheduled || res.CalendarWarning != "" {
			t.Fatalf("restore: %v %+v", err, res)
		}
		if len(cal.cancelled) != 2 || !cal.cancelled[0] || cal.cancelled[1] || cal.synced != 0 {
			t.Fatalf("calendar calls: %+v", cal)
		}
		// Same status again touches nothing.
		if _, err := svc.Update(ctx, tid, m.ID, status(StatusScheduled)); err != nil || len(cal.cancelled) != 2 {
			t.Fatalf("no-op: %v %+v", err, cal)
		}
	})

	t.Run("restore books a new event when Google lost the old one", func(t *testing.T) {
		cal := &fakeCalendar{}
		svc := NewService(db, cal, zap.NewNop())
		m := newMeeting()
		if _, err := svc.Update(ctx, tid, m.ID, status(StatusCancelled)); err != nil {
			t.Fatal(err)
		}
		cal.setErr = ErrEventGone
		res, err := svc.Update(ctx, tid, m.ID, status(StatusScheduled))
		if err != nil || res.CalendarWarning != "" || cal.synced != 1 || res.GoogleEventID == nil || *res.GoogleEventID != "ev-new" {
			t.Fatalf("resync: %v %+v %+v", err, res, cal)
		}
	})

	t.Run("calendar failure is reported, local change stands", func(t *testing.T) {
		cal := &fakeCalendar{setErr: errors.New("google down")}
		svc := NewService(db, cal, zap.NewNop())
		m := newMeeting()
		res, err := svc.Update(ctx, tid, m.ID, status(StatusCancelled))
		if err != nil || res.Status != StatusCancelled || res.CalendarWarning == "" {
			t.Fatalf("want warning: %v %+v", err, res)
		}
	})

	t.Run("restore refused when another meeting took the time", func(t *testing.T) {
		svc := NewService(db, &fakeCalendar{}, zap.NewNop())
		m := newMeeting()
		if _, err := svc.Update(ctx, tid, m.ID, status(StatusCancelled)); err != nil {
			t.Fatal(err)
		}
		// A booking 15 minutes into the cancelled 30-minute meeting.
		db.ScheduledMeeting.Create().SetTenantID(tid).SetScheduledAt(m.ScheduledAt.Add(15 * time.Minute)).ExecX(ctx)
		if _, err := svc.Update(ctx, tid, m.ID, status(StatusScheduled)); !errors.Is(err, ErrSlotTaken) {
			t.Fatalf("want ErrSlotTaken, got %v", err)
		}
	})

	t.Run("calendar event removed, meeting kept", func(t *testing.T) {
		cal := &fakeCalendar{}
		svc := NewService(db, cal, zap.NewNop())
		m := newMeeting()
		if err := svc.RemoveCalendarEvent(ctx, tid, m.ID); err != nil {
			t.Fatal(err)
		}
		got := db.ScheduledMeeting.GetX(ctx, m.ID)
		if got.GoogleEventID != nil || len(cal.removed) != 1 || !cal.removed[0] {
			t.Fatalf("event id %v, removed %v", got.GoogleEventID, cal.removed)
		}
	})

	t.Run("invalid status", func(t *testing.T) {
		svc := NewService(db, &fakeCalendar{}, zap.NewNop())
		if _, err := svc.Update(ctx, tid, newMeeting().ID, status("gone")); !errors.Is(err, ErrInvalidStatus) {
			t.Fatalf("want ErrInvalidStatus, got %v", err)
		}
	})

	t.Run("delete removes the event, telling the guest only when still on", func(t *testing.T) {
		cal := &fakeCalendar{}
		svc := NewService(db, cal, zap.NewNop())
		on := newMeeting()
		if w, err := svc.Delete(ctx, tid, on.ID); err != nil || w != "" {
			t.Fatalf("delete: %v %q", err, w)
		}
		off := newMeeting()
		if _, err := svc.Update(ctx, tid, off.ID, status(StatusCancelled)); err != nil {
			t.Fatal(err)
		}
		cal.removeErr = errors.New("google down")
		w, err := svc.Delete(ctx, tid, off.ID)
		if err != nil || w == "" {
			t.Fatalf("delete with calendar down: %v %q", err, w)
		}
		if len(cal.removed) != 2 || !cal.removed[0] || cal.removed[1] {
			t.Fatalf("notify flags: %+v", cal.removed)
		}
		if n := db.ScheduledMeeting.Query().Where(scheduledmeeting.IDIn(on.ID, off.ID)).CountX(ctx); n != 0 {
			t.Fatalf("rows left: %d", n)
		}
		if _, err := svc.Delete(ctx, tid, on.ID); !ent.IsNotFound(err) {
			t.Fatalf("second delete: %v", err)
		}
	})
}
