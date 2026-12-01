package meetings

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

// A time block removes its slots from booking (plus the gap), reports the meeting it overlaps,
// survives a booking settings save, and frees its slots again once removed.
func TestTimeBlocks(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("Bl " + tid.String()).SetSlug("bl-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ScheduledMeeting.Delete().Where(scheduledmeeting.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	nbo := sharedcache.TimezoneLocation("Africa/Nairobi")
	now := time.Date(2026, 12, 1, 6, 0, 0, 0, nbo)
	if err := metastore.SetKeys(ctx, db, tid, map[string]any{metaBooking: BookingSettings{
		DurationMinutes: 60, BufferMinutes: 0, BufferSet: true, StepMinutes: 60, MaxDaysAhead: 60,
	}}); err != nil {
		t.Fatal(err)
	}
	// A meeting at 10:00 that the 09:30 to 11:00 block overlaps.
	m := db.ScheduledMeeting.Create().SetTenantID(tid).SetScheduledAt(time.Date(2026, 12, 8, 10, 0, 0, 0, nbo)).SetDurationMinutes(60).SaveX(ctx)

	// Bad input is refused.
	for name, in := range map[string]TimeBlockInput{
		"no title":   {StartAt: now.Add(time.Hour), EndAt: now.Add(2 * time.Hour)},
		"backwards":  {Title: "x", StartAt: now.Add(2 * time.Hour), EndAt: now.Add(time.Hour)},
		"past":       {Title: "x", StartAt: now.Add(-3 * time.Hour), EndAt: now.Add(-time.Hour)},
		"too long":   {Title: "x", StartAt: now.Add(time.Hour), EndAt: now.Add(15 * 24 * time.Hour)},
		"far future": {Title: "x", StartAt: now.Add(400 * 24 * time.Hour), EndAt: now.Add(400*24*time.Hour + time.Hour)},
	} {
		if _, err := AddTimeBlock(ctx, db, tid, in, "", now); !errors.Is(err, ErrInvalidBlock) {
			t.Errorf("%s: want ErrInvalidBlock, got %v", name, err)
		}
	}

	res, err := AddTimeBlock(ctx, db, tid, TimeBlockInput{Title: " Site visit ", StartAt: time.Date(2026, 12, 8, 9, 30, 0, 0, nbo),
		EndAt: time.Date(2026, 12, 8, 11, 0, 0, 0, nbo)}, "owner@example.com", now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Block.Title != "Site visit" || res.Block.ID == "" || res.Block.CreatedBy != "owner@example.com" {
		t.Fatalf("block = %+v", res.Block)
	}
	if len(res.Overlaps) != 1 || res.Overlaps[0].ID != m.ID {
		t.Fatalf("overlaps = %v, want the 10:00 meeting", res.Overlaps)
	}

	sso := sharedcache.OpeningHours{"tuesday": {{Open: 9 * 60, Close: 14 * 60}}}
	a := NewAvailability(db, nil, func(context.Context, uuid.UUID) (sharedcache.OpeningHours, *time.Location) { return sso, nbo })
	a.now = func() time.Time { return now }
	starts := func() []int {
		plan, err := a.Plan(ctx, tid, "2026-12-08", "2026-12-08", "")
		if err != nil {
			t.Fatal(err)
		}
		var out []int
		for _, s := range plan.Slots["2026-12-08"] {
			out = append(out, s.Start.In(nbo).Hour())
		}
		return out
	}
	// 09:00 overlaps the block, 10:00 the block and the meeting; 11:00 on is free.
	if got := starts(); !equalInts(got, []int{11, 12, 13}) {
		t.Fatalf("slots with block = %v, want [11 12 13]", got)
	}

	// Saving the booking settings keeps the blocks.
	if _, err := SaveBookingSettings(ctx, db, tid, BookingSettings{DurationMinutes: 60, StepMinutes: 60, MaxDaysAhead: 60}); err != nil {
		t.Fatal(err)
	}
	if got := LoadTimeBlocks(ctx, db, tid); len(got) != 1 {
		t.Fatalf("blocks after a settings save = %d, want 1", len(got))
	}

	if err := DeleteTimeBlock(ctx, db, tid, "nope", now); !errors.Is(err, ErrBlockNotFound) {
		t.Fatalf("delete unknown: %v", err)
	}
	if err := DeleteTimeBlock(ctx, db, tid, res.Block.ID, now); err != nil {
		t.Fatal(err)
	}
	if got := starts(); !equalInts(got, []int{9, 11, 12, 13}) {
		t.Fatalf("slots after removing = %v, want [9 11 12 13]", got)
	}
}

// Blocks added at the same time are all kept (each write holds the booking lock).
func TestTimeBlocksConcurrentAdds(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("Bc " + tid.String()).SetSlug("bc-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })
	now := time.Now()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := now.Add(time.Duration(i+1) * time.Hour)
			if _, err := AddTimeBlock(ctx, db, tid, TimeBlockInput{Title: "b", StartAt: start, EndAt: start.Add(30 * time.Minute)}, "", now); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := LoadTimeBlocks(ctx, db, tid); len(got) != 8 {
		t.Fatalf("blocks = %d, want 8", len(got))
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
