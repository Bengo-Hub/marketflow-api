package meetings

import (
	"context"
	"database/sql"
	"os"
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

// A booked meeting blocks its time plus the gap on both sides, a closed date has no slots, and a
// reason's own length is used.
func TestAvailabilityPlan(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("Av " + tid.String()).SetSlug("av-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ScheduledMeeting.Delete().Where(scheduledmeeting.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	nbo := sharedcache.TimezoneLocation("Africa/Nairobi")
	// Two Tuesdays well inside the 60-day horizon, from a fixed "now".
	now := time.Date(2026, 12, 1, 6, 0, 0, 0, nbo)
	day, closed := "2026-12-08", "2026-12-15"
	if err := metastore.SetKeys(ctx, db, tid, map[string]any{metaBooking: BookingSettings{
		DurationMinutes: 60, BufferMinutes: 30, BufferSet: true, StepMinutes: 30, MaxDaysAhead: 60, MinNoticeHours: 2,
		ClosedDates: []string{closed}, Reasons: []BookingReason{{Key: "pos_demo", Label: "POS demo"}, {Key: "erp_demo", Label: "ERP demo", DurationMinutes: 120}},
	}}); err != nil {
		t.Fatal(err)
	}
	db.ScheduledMeeting.Create().SetTenantID(tid).SetScheduledAt(time.Date(2026, 12, 8, 11, 0, 0, 0, nbo)).SetDurationMinutes(60).ExecX(ctx)

	sso := sharedcache.OpeningHours{"tuesday": {{Open: 9 * 60, Close: 17 * 60}}}
	a := NewAvailability(db, nil, func(context.Context, uuid.UUID) (sharedcache.OpeningHours, *time.Location) { return sso, nbo })
	a.now = func() time.Time { return now }

	plan, err := a.Plan(ctx, tid, day, closed, "pos_demo")
	if err != nil {
		t.Fatal(err)
	}
	starts := map[string]bool{}
	for _, s := range plan.Slots[day] {
		starts[s.Start.In(nbo).Format("15:04")] = true
	}
	if !starts["09:00"] || starts["10:30"] || starts["11:00"] || starts["12:00"] || !starts["12:30"] || !starts["16:00"] {
		t.Fatalf("slots on %s = %v", day, starts)
	}
	if len(plan.Slots[closed]) != 0 {
		t.Fatalf("closed date has slots: %v", plan.Slots[closed])
	}
	erp, err := a.Plan(ctx, tid, day, day, "erp_demo")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range erp.Slots[day] {
		if s.End.Sub(s.Start) != 2*time.Hour || s.Start.In(nbo).Format("15:04") == "15:30" {
			t.Fatalf("a 2-hour reason must end by 17:00: %v", s)
		}
	}
	ok, _, err := a.SlotOpen(ctx, tid, time.Date(2026, 12, 8, 12, 30, 0, 0, nbo), "pos_demo")
	if err != nil || !ok {
		t.Fatalf("12:30 must be open: %v %v", ok, err)
	}
	if ok, _, _ := a.SlotOpen(ctx, tid, time.Date(2026, 12, 8, 12, 0, 0, 0, nbo), "pos_demo"); ok {
		t.Fatal("12:00 is inside the gap")
	}
}
