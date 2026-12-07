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

// The funnel listing holds published funnels of active businesses only: a draft is not served and
// a paused business's pages are not either.
func TestSitemapFunnelsListsPublishedOfActiveOnly(t *testing.T) {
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
	active, paused := uuid.New(), uuid.New()
	db.Tenant.Create().SetID(active).SetName("sf-a-" + suffix).SetSlug("sf-a-" + suffix).SetStatus("active").SetBusinessType("retail").ExecX(ctx)
	db.Tenant.Create().SetID(paused).SetName("sf-p-" + suffix).SetSlug("sf-p-" + suffix).SetStatus("suspended").SetBusinessType("retail").ExecX(ctx)
	live := db.Funnel.Create().SetTenantID(active).SetName("live").SetSlug("sf-live-" + suffix).SetStatus("published").SaveX(ctx)
	draft := db.Funnel.Create().SetTenantID(active).SetName("draft").SetSlug("sf-draft-" + suffix).SaveX(ctx)
	hidden := db.Funnel.Create().SetTenantID(paused).SetName("hidden").SetSlug("sf-hidden-" + suffix).SetStatus("published").SaveX(ctx)
	t.Cleanup(func() {
		for _, id := range []uuid.UUID{live.ID, draft.ID, hidden.ID} {
			_ = db.Funnel.DeleteOneID(id).Exec(ctx)
		}
		_ = db.Tenant.DeleteOneID(active).Exec(ctx)
		_ = db.Tenant.DeleteOneID(paused).Exec(ctx)
	})

	rec := httptest.NewRecorder()
	NewPublicHandler(db, nil, nil, nil, nil, nil, nil, zap.NewNop()).
		ListSitemapFunnels(rec, httptest.NewRequest(http.MethodGet, "/api/v1/public/sitemap/funnels", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Funnels []SitemapFunnel `json:"funnels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, f := range body.Funnels {
		listed[f.Slug] = true
	}
	if !listed[live.Slug] {
		t.Fatal("the published funnel of an active business is missing")
	}
	if listed[draft.Slug] || listed[hidden.Slug] {
		t.Fatal("a draft or a paused business's funnel is listed")
	}
}
