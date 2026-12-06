package webhooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// The sitemap lists active Forever businesses only: other business types have no MarketFlow page
// (their /p link goes to their own site) and a paused business's page is not served.
func TestSitemapProfilesListsActiveFLPOnly(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testWebhooksPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	defer sqlDB.Close()
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	defer db.Close()
	ctx := context.Background()

	suffix := uuid.NewString()[:8]
	seed := []struct{ slug, status, businessType string }{
		{"sm-flp-" + suffix, "active", "flp"},
		{"sm-paused-" + suffix, "suspended", "flp"},
		{"sm-shop-" + suffix, "active", "retail"},
	}
	var ids []uuid.UUID
	for _, s := range seed {
		id := uuid.New()
		if _, err := db.Tenant.Create().SetID(id).SetName(s.slug).SetSlug(s.slug).SetStatus(s.status).SetBusinessType(s.businessType).Save(ctx); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
		ids = append(ids, id)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_ = db.Tenant.DeleteOneID(id).Exec(ctx)
		}
	})

	rec := httptest.NewRecorder()
	NewPublicHandler(db, nil, nil, nil, nil, nil, nil, zap.NewNop()).
		ListSitemapProfiles(rec, httptest.NewRequest(http.MethodGet, "/api/v1/public/sitemap/profiles", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Profiles []SitemapProfile `json:"profiles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, p := range body.Profiles {
		listed[p.Slug] = true
		if p.UpdatedAt.IsZero() {
			t.Fatalf("%s has no updated_at", p.Slug)
		}
	}
	if !listed[seed[0].slug] {
		t.Fatal("the active Forever business is missing")
	}
	if listed[seed[1].slug] || listed[seed[2].slug] {
		t.Fatal("a paused or non-Forever business is listed")
	}
}
