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

// Saving a campaign changes only the metadata keys sent, and null removes one: the launch, the
// optimiser and the daily figures keep their notes on the same row.
func TestUpdateKeepsOtherMetadata(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("CU " + tid.String()).SetSlug("cu-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	c := db.Campaign.Create().SetTenantID(tid).SetName("July leads").SetMetadata(map[string]any{
		"launch": map[string]any{"state": "failed"}, "objective": "traffic", "note": "old",
	}).SaveX(ctx)
	s := NewService(db, zap.NewNop())

	name := "August leads"
	got, err := s.Update(ctx, tid, c.ID, UpdateInput{Name: &name, Metadata: map[string]any{"objective": "leads", "note": nil}})
	if err != nil {
		t.Fatal(err)
	}
	launch, _ := got.Metadata["launch"].(map[string]any)
	if _, there := got.Metadata["note"]; there || got.Name != name || got.Metadata["objective"] != "leads" || launch["state"] != "failed" {
		t.Fatalf("saved campaign: %q %v", got.Name, got.Metadata)
	}
}
