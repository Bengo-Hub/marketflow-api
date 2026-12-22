package analytics

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// The platform rollup counts stored creative files by state and kind; purged
// files are not counted. The rollup reads every tenant, so the test runs in its own
// schema: in the shared database other packages' tests added and removed files between
// its two reads and it failed now and then.
func TestPlatformUsageCreativeStorage(t *testing.T) {
	db := openIsolatedDB(t)
	ctx := context.Background()
	h := NewHandler(db, zap.NewNop())
	tid := uuid.New()
	// Files, then versions, then the brief: the foreign keys need this order.
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = db.CreativeAsset.Delete().Where(creativeasset.TenantID(tid)).Exec(bg)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantID(tid)).Exec(bg)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantID(tid)).Exec(bg)
	})
	figure := func(state, kind string) (int64, int) {
		t.Helper()
		data, err := h.platformUsage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cs := data["creative_storage"].(map[string]any)
		k, _ := cs[state].(map[string]any)["by_kind"].(map[string]any)[kind].(map[string]any)
		if k == nil {
			return 0, 0
		}
		return k["bytes"].(int64), k["files"].(int)
	}
	draftBytes, draftFiles := figure("drafts", "video")
	keptBytes, _ := figure("kept", "video")

	// creative_assets.version_id references creative_versions, so make a real version.
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("storage").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetFormat("1080x1350").SaveX(ctx)
	exp := time.Now().Add(time.Hour)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").SetStorageKey("a").SetURL("https://x/a.mp4").
		SetBytes(3_000_000_000).SetExpiresAt(exp).SaveX(ctx) // above int32: SUM must not overflow or fail to scan
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").SetStorageKey("b").SetURL("https://x/b.mp4").
		SetBytes(500).SaveX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").SetStorageKey("c").SetURL("https://x/c.mp4").
		SetBytes(9999).SetExpiresAt(exp).SetPurgedAt(time.Now()).SaveX(ctx)

	gotDraftBytes, gotDraftFiles := figure("drafts", "video")
	gotKeptBytes, _ := figure("kept", "video")
	if gotDraftBytes-draftBytes != 3_000_000_000 || gotDraftFiles-draftFiles != 1 || gotKeptBytes-keptBytes != 500 {
		t.Fatalf("drafts +%d bytes +%d files, kept +%d bytes", gotDraftBytes-draftBytes, gotDraftFiles-draftFiles, gotKeptBytes-keptBytes)
	}
}

// openIsolatedDB is openDB on a schema of the test's own, dropped when it ends, for a test
// that reads platform-wide totals.
func openIsolatedDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	admin, err := sql.Open("pgx", testAnalyticsPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := admin.Ping(); err != nil {
		_ = admin.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	ctx := context.Background()
	schema := "an_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	sqlDB, err := sql.Open("pgx", testAnalyticsPostgresDSN+"&search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close()
	})
	if err := db.Schema.Create(ctx); err != nil {
		t.Fatalf("schema create: %v", err)
	}
	return db
}
