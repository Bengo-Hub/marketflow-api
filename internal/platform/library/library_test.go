package library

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
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

func testDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func plan(limits map[string]int, bypass bool) func(context.Context, string) *subscriptions.Entitlements {
	return func(context.Context, string) *subscriptions.Entitlements {
		return &subscriptions.Entitlements{Limits: limits, IsDemoBypass: bypass}
	}
}

// A Starter plan (50 files, 500 MB, 20 uploads a day) refuses the 51st file and the 21st upload of
// the day with the next plan up; the demo bypass and a plan without the keys have no limits.
func TestGuardLimits(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	tid := uuid.New()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	db.Tenant.Create().SetID(tid).SetName("Lib").SetSlug("lib-" + tid.String()[:8]).SetBusinessType("saas").ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })
	files, today := 50, 0
	g := &Guard{DB: db, Now: func() time.Time { return now },
		Ents:        plan(map[string]int{LimitFiles: 50, LimitMB: 500, LimitUploads: 20}, false),
		BrandImages: func(map[string]any, uuid.UUID, string) (int, int64, int) { return files, 10 << 20, today }}
	var le *LimitError
	if err := g.Check(ctx, tid, 1, 1000, true); !errors.As(err, &le) || le.Limit != LimitFiles || le.PlanHint != "MarketFlow Lite keeps 150 files and 2 GB" {
		t.Fatalf("51st file: %v", err)
	}
	files, today = 10, 20
	if err := g.Check(ctx, tid, 1, 1000, true); !errors.As(err, &le) || le.Limit != LimitUploads {
		t.Fatalf("21st upload: %v", err)
	}
	if err := g.Check(ctx, tid, 1, 1000, false); err != nil {
		t.Fatalf("an approval is not an upload: %v", err)
	}
	if err := g.Check(ctx, tid, 1, 600<<20, false); !errors.As(err, &le) || le.Limit != LimitMB {
		t.Fatalf("space: %v", err)
	}
	u, err := g.UsageOf(ctx, tid)
	if err != nil || u.Files.Used != 10 || u.Files.Limit != 50 || u.Megabytes.Used != 10 || u.UploadsToday.Limit != 20 || u.Plan != "MarketFlow Starter" {
		t.Fatalf("usage %+v %v", u, err)
	}
	g.Ents = plan(nil, true)
	if err := g.Check(ctx, tid, 100, 1<<40, true); err != nil {
		t.Fatalf("demo bypass: %v", err)
	}
	g.Ents = plan(map[string]int{"max_leads": 5}, false)
	if err := g.Check(ctx, tid, 100, 1<<40, true); err != nil {
		t.Fatalf("plan without library keys: %v", err)
	}
}

func TestPlatformCap(t *testing.T) {
	db := testDB(t)
	n := int64(defaultDailyWriteCap - 1)
	g := &Guard{DB: db, Incr: func(context.Context, string, time.Duration) (int64, error) { n++; return n, nil }}
	if err := g.Reserve(context.Background(), 1); err != nil { // the 20000th file of the day
		t.Fatal(err)
	}
	if err := g.Reserve(context.Background(), 1); !errors.Is(err, ErrPlatformCap) {
		t.Fatalf("past the cap: %v", err)
	}
	if hint(50) != "MarketFlow Lite keeps 150 files and 2 GB" || hint(3000) != "" || sizeWords(15360) != "15 GB" || sizeWords(500) != "500 MB" {
		t.Fatal("hints")
	}
}
