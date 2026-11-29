package sequences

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
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
)

// The sequences list searches the name (every word must match) alongside the active filter.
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
	db.Tenant.Create().SetID(tid).SetName("SS " + tid.String()).SetSlug("ss-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	mk := func(name string, active bool) {
		db.NurtureSequence.Create().SetTenantID(tid).SetName(name).SetTriggerEvent("lead.created").
			SetActive(active).SetSteps([]map[string]any{}).ExecX(ctx)
	}
	mk("Welcome new leads", true)
	mk("Welcome back", false)
	mk("Reorder reminder", true)
	s := NewService(db, zap.NewNop())

	if _, total, err := s.List(ctx, ListInput{TenantID: tid, Search: "welcome"}); err != nil || total != 2 {
		t.Fatalf("search welcome: total=%d err=%v, want 2", total, err)
	}
	active := true
	if _, total, _ := s.List(ctx, ListInput{TenantID: tid, Search: "welcome", Active: &active}); total != 1 {
		t.Fatalf("search with active: total=%d, want 1", total)
	}
	if _, total, _ := s.List(ctx, ListInput{TenantID: tid, Search: "welcome leads"}); total != 1 {
		t.Fatalf("every word must match: total=%d, want 1", total)
	}
}
