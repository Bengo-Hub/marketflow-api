package tasks

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/task"
)

// The tasks list searches the title or description (every word must match) with the status filter.
func TestListSearch(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("TS " + tid.String()).SetSlug("ts-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Task.Delete().Where(task.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	mk := func(title, desc, status string) {
		db.Task.Create().SetTenantID(tid).SetEntityType("lead").SetEntityID(uuid.New()).
			SetTitle(title).SetDescription(desc).SetStatus(status).ExecX(ctx)
	}
	mk("Call Jane", "about the aloe order", "open")
	mk("Send quote", "aloe gel, 3 tubes", "done")
	mk("Follow up", "", "open")
	s := NewService(db, zap.NewNop())

	if _, total, err := s.List(ctx, ListInput{TenantID: tid, Search: "aloe"}); err != nil || total != 2 {
		t.Fatalf("search aloe: total=%d err=%v, want 2", total, err)
	}
	open := "open"
	if _, total, _ := s.List(ctx, ListInput{TenantID: tid, Search: "aloe", Status: &open}); total != 1 {
		t.Fatalf("search with status: total=%d, want 1", total)
	}
	if _, total, _ := s.List(ctx, ListInput{TenantID: tid, Search: "call order"}); total != 1 {
		t.Fatalf("words across title and description: total=%d, want 1", total)
	}
}
