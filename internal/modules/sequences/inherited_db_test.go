package sequences

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
)

// The default follow-up is inherited, never copied (owner, 2026-12-02): a tenant sees it once in
// its list, marked inherited; changing it makes the tenant's own row; it cannot be deleted.
func TestInheritedFollowUp(t *testing.T) {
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
	mkTenant := func() uuid.UUID {
		id := uuid.New()
		db.Tenant.Create().SetID(id).SetName("IF " + id.String()).SetSlug("if-" + id.String()).ExecX(ctx)
		t.Cleanup(func() {
			_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(id)).Exec(ctx)
			_ = db.Tenant.DeleteOneID(id).Exec(ctx)
		})
		return id
	}
	tpl, err := leadresponse.DefaultTemplate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if tpl == nil {
		home := mkTenant()
		tpl = db.NurtureSequence.Create().SetTenantID(home).SetScope("platform").SetName("Instant follow-up").
			SetTriggerEvent(leadresponse.TriggerLeadCreated).SetActive(true).
			SetSteps([]map[string]any{{"delay_hours": 0, "channel": "email", "subject": "Hi", "body": "Hello"}}).
			SetMetadata(map[string]any{leadresponse.TemplateFlag: true}).SaveX(ctx)
	}
	tid := mkTenant()
	s := NewService(db, zap.NewNop())

	list, total, err := s.List(ctx, ListInput{TenantID: tid})
	if err != nil || total != 1 || len(list) != 1 || list[0].ID != tpl.ID || !isInherited(list[0]) {
		t.Fatalf("the inherited follow-up is listed once: total=%d err=%v", total, err)
	}
	if got, err := s.Get(ctx, tid, tpl.ID); err != nil || !isInherited(got) {
		t.Fatalf("get inherited: %v", err)
	}
	if err := s.Delete(ctx, tid, tpl.ID); !errors.Is(err, ErrInherited) {
		t.Fatalf("deleting the inherited follow-up is refused: %v", err)
	}
	mine := []map[string]any{{"delay_hours": 0, "channel": "email", "subject": "Our words", "body": "Hi"}}
	own, err := s.Update(ctx, tid, tpl.ID, UpdateInput{Steps: mine})
	if err != nil || own.ID == tpl.ID || own.TenantID != tid || !leadresponse.IsDefaultCopy(own) {
		t.Fatalf("changing it makes the tenant's own row: %+v %v", own, err)
	}
	if fresh, _ := db.NurtureSequence.Get(ctx, tpl.ID); len(fresh.Steps) == 0 || fresh.Steps[0]["subject"] == "Our words" {
		t.Fatal("the platform template must not change")
	}
	list, total, _ = s.List(ctx, ListInput{TenantID: tid})
	if total != 1 || list[0].ID != own.ID || isInherited(list[0]) {
		t.Fatalf("after customising only the tenant's own row is listed: total=%d", total)
	}
}
