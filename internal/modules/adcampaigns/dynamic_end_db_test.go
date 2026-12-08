package adcampaigns

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
)

// Meta does not let anyone delete or archive a dynamic creative ad (docs read 2026-12-08), so
// ending or deleting a dynamic boost pauses it instead and says so; MarketFlow's record stays.
func TestEndPausesADynamicBoostInstead(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("DC " + tid.String()).SetSlug("dc-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID("act_1").SetDisplayName("Shop Meta").SetStatus("active").SaveX(ctx)
	boost := db.Campaign.Create().SetTenantID(tid).SetName("Boost").SetPlatform("meta").SetStatus("active").SetMetaCampaignID("900").
		SetMetadata(map[string]any{"launch": map[string]any{"state": map[string]any{"stage": "live", "dynamic": map[string]any{}}}}).SaveX(ctx)
	m := &fakeSource{platform: Meta, accType: "meta_ad_account"}
	svc := NewWithSources(db, nil, zap.NewNop(), m)

	for _, purge := range []bool{true, false} {
		if err := svc.End(ctx, tid, Meta, acc.ID.String(), "900", "Boost", "owner@shop.example", purge); !errors.Is(err, ErrPausedInstead) {
			t.Fatalf("purge=%v: %v", purge, err)
		}
	}
	if m.ended != 0 || len(m.toggled) != 2 || m.toggled[0] {
		t.Fatalf("paused, never ended: ended %d toggled %v", m.ended, m.toggled)
	}
	if got := db.Campaign.GetX(ctx, boost.ID); got.Status != "paused" {
		t.Fatalf("record status %s", got.Status)
	}
}
