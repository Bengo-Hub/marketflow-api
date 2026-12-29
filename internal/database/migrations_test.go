package database

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	atlasmigrate "ariga.io/atlas/sql/migrate"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/customagent"
)

const testPostgresDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

// Once the schema is migrated, running the migration again must plan nothing. Postgres stores a
// partial index predicate in its own canonical form, and Atlas compares predicates as text, so an
// IndexWhere written any other way makes every startup drop and rebuild that index under an
// ACCESS EXCLUSIVE lock on its table, which deadlocks with live traffic (and with tests running
// in parallel against the same database).
func TestRunMigrationsIsIdempotent(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()

	if err := RunMigrations(ctx, client); err != nil {
		t.Fatal(err)
	}
	var planned []string
	// Record the second run's plan instead of applying it.
	record := schema.WithApplyHook(func(schema.Applier) schema.Applier {
		return schema.ApplyFunc(func(_ context.Context, _ dialect.ExecQuerier, plan *atlasmigrate.Plan) error {
			for _, c := range plan.Changes {
				planned = append(planned, c.Cmd)
			}
			return nil
		})
	})
	if err := client.Schema.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	if len(planned) > 0 {
		t.Fatalf("a migrated schema still plans %d changes:\n%s", len(planned), strings.Join(planned, "\n"))
	}
}

// Purchases from before contacts.RecordPurchase are counted from the timeline, once.
func TestApplyFixupsCountsPurchases(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Fixups " + tid.String()).SetSlug("fixups-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
		_ = db.Close()
	})
	newest := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	buyer := db.Contact.Create().SetTenantID(tid).SetPhone("0712000201").SaveX(ctx)
	other := db.Contact.Create().SetTenantID(tid).SetPhone("0712000202").SaveX(ctx)
	log := func(id uuid.UUID, kind string, at time.Time) {
		db.Activity.Create().SetTenantID(tid).SetEntityType("contact").SetEntityID(id).SetActivityType(kind).SetPerformedAt(at).ExecX(ctx)
	}
	log(buyer.ID, "order", newest)
	log(buyer.ID, "order", newest.Add(-72*time.Hour))
	log(other.ID, "note", newest)
	for range 2 {
		if err := ApplyFixups(ctx, sqlDB); err != nil {
			t.Fatal(err)
		}
		c := db.Contact.GetX(ctx, buyer.ID)
		if c.TotalOrders != 2 || c.LastOrderAt == nil || !c.LastOrderAt.Equal(newest) || c.LifecycleStage != "customer" {
			t.Fatalf("buyer: %d orders, last %v, %s", c.TotalOrders, c.LastOrderAt, c.LifecycleStage)
		}
		if c := db.Contact.GetX(ctx, other.ID); c.TotalOrders != 0 || c.LastOrderAt != nil || c.LifecycleStage != "lead" {
			t.Fatalf("a contact who bought nothing: %d, %v, %s", c.TotalOrders, c.LastOrderAt, c.LifecycleStage)
		}
	}
}

// A team member the old setup switched off comes back on; one the owner switched off stays off.
func TestApplyFixupsBringsTheTeamBack(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Team " + tid.String()).SetSlug("team-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.CustomAgent.Delete().Where(customagent.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
		_ = db.Close()
	})
	off := func(key string, meta map[string]any) uuid.UUID {
		meta["key"] = key
		return db.CustomAgent.Create().SetTenantID(tid).SetName(key).SetIsActive(false).SetMetadata(meta).SaveX(ctx).ID
	}
	bySetup := off("sales_rep", map[string]any{"kind": "team_member", "set_by": "team_setup"})
	byOwner := off("strategist", map[string]any{"kind": "team_member"})
	own := off("my agent", map[string]any{"kind": "crm"})
	if err := ApplyFixups(ctx, sqlDB); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[uuid.UUID]bool{bySetup: true, byOwner: false, own: false} {
		if a := db.CustomAgent.GetX(ctx, id); a.IsActive != want {
			t.Errorf("%s: on = %t, want %t", a.Name, a.IsActive, want)
		}
	}
}

// The fixups run on every migrate, so they must be idempotent, and the embedding upsert's
// ON CONFLICT (entry_id, chunk_index) needs their unique index.
func TestApplyFixupsIdempotent(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	ctx := context.Background()
	var exists bool
	_ = sqlDB.QueryRowContext(ctx, `SELECT to_regclass('knowledge_base_embeddings') IS NOT NULL`).Scan(&exists)
	if !exists {
		t.Skip("knowledge_base_embeddings not in the local database")
	}
	for i := 0; i < 2; i++ {
		if err := ApplyFixups(ctx, sqlDB); err != nil {
			t.Fatal(err)
		}
	}
	var unique bool
	if err := sqlDB.QueryRowContext(ctx, `SELECT indisunique FROM pg_index WHERE indexrelid = 'kb_embeddings_entry_chunk'::regclass`).Scan(&unique); err != nil || !unique {
		t.Fatalf("unique index missing: %v", err)
	}
	var ivfflat bool
	if err := sqlDB.QueryRowContext(ctx, `SELECT to_regclass('kb_embeddings_vector_idx') IS NOT NULL`).Scan(&ivfflat); err != nil || ivfflat {
		t.Fatalf("the unused ivfflat index is still there (err %v)", err)
	}
}

// The ivfflat index is dropped on every start, so a fresh database built from the 2026-04-09
// migration loses it too, and the drop sits after the unique index the embedding upsert needs.
func TestFixupsDropTheIVFFlatIndex(t *testing.T) {
	unique, drop := -1, -1
	for i, s := range fixups {
		switch {
		case strings.Contains(s, "CREATE UNIQUE INDEX IF NOT EXISTS kb_embeddings_entry_chunk"):
			unique = i
		case s == "DROP INDEX IF EXISTS kb_embeddings_vector_idx":
			drop = i
		}
	}
	if unique < 0 || drop < unique {
		t.Fatalf("fixups must create kb_embeddings_entry_chunk, then drop kb_embeddings_vector_idx (unique at %d, drop at %d)", unique, drop)
	}
}
