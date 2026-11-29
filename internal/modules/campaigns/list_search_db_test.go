package campaigns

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
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
)

// The campaigns list searches the name (every word must match) alongside the status filter.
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
	db.Tenant.Create().SetID(tid).SetName("CS " + tid.String()).SetSlug("cs-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	db.Campaign.Create().SetTenantID(tid).SetName("December sale leads").ExecX(ctx)
	db.Campaign.Create().SetTenantID(tid).SetName("December retargeting").SetStatus("active").ExecX(ctx)
	db.Campaign.Create().SetTenantID(tid).SetName("Recruitment").ExecX(ctx)
	s := NewService(db, zap.NewNop())

	if _, total, err := s.List(ctx, ListInput{TenantID: tid, Search: "december"}); err != nil || total != 2 {
		t.Fatalf("search december: total=%d err=%v, want 2", total, err)
	}
	active := "active"
	if _, total, _ := s.List(ctx, ListInput{TenantID: tid, Search: "december", Status: &active}); total != 1 {
		t.Fatalf("search with status: total=%d, want 1", total)
	}
	if _, total, _ := s.List(ctx, ListInput{TenantID: tid, Search: "sale december"}); total != 1 {
		t.Fatalf("every word must match: total=%d, want 1", total)
	}
}
