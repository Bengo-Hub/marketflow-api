package outletview_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/platform/outletview"
)

// A merged-in outlet sees its own contacts only; the business's other outlet also sees those that
// name no outlet; a request with no outlet sees all. What a request creates is tagged.
func TestOutletView(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || raw.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, raw)))
	defer db.Close()
	outletview.Register(db)
	ctx := context.Background()
	tenant, hq, nook := uuid.New(), uuid.New().String(), uuid.New().String()
	db.Tenant.Create().SetID(tenant).SetName("Outlet view").SetSlug("outlet-view-" + tenant.String()[:8]).
		SetMetadata(map[string]any{"outlet_profiles": map[string]any{nook: map[string]any{}}}).SaveX(ctx)
	add := func(ctx context.Context, name string, md map[string]any) {
		db.Contact.Create().SetTenantID(tenant).SetFirstName(name).SetMetadata(md).SaveX(ctx)
	}
	defer func() {
		db.Contact.Delete().Where(contact.TenantID(tenant)).ExecX(ctx)
		db.Tenant.DeleteOneID(tenant).ExecX(ctx)
	}()
	add(ctx, "untagged", map[string]any{})
	add(outletview.Creating(ctx, nook), "nook", map[string]any{"source": "web"})
	add(outletview.Creating(ctx, hq), "hq", nil)

	for name, tc := range map[string]struct {
		outlet string
		want   int
	}{"all": {"", 3}, "nook": {nook, 1}, "hq": {hq, 2}} {
		var got int
		h := outletview.Middleware(db)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = db.Contact.Query().Where(contact.TenantID(tenant)).CountX(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Tenant-ID", tenant.String())
		req.Header.Set("X-Outlet-ID", tc.outlet)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if got != tc.want {
			t.Errorf("%s: got %d contacts, want %d", name, got, tc.want)
		}
	}
}
