package shortlinks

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
	"github.com/bengobox/marketflow-api/internal/ent/shortlink"
)

const testPostgresDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

// On a business's own domain (tenant slug passed) a short link resolves only when that business
// owns it; on the app host (no slug) every link resolves as before.
func TestResolveOnTenantDomainRefusesOtherTenantsLinks(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	ctx := context.Background()
	owner, other := uuid.New(), uuid.New()
	ownerSlug, otherSlug := "sl-"+owner.String()[:8], "sl-"+other.String()[:8]
	for id, slug := range map[uuid.UUID]string{owner: ownerSlug, other: otherSlug} {
		if _, err := client.Tenant.Create().SetID(id).SetName("Short Link Test").SetSlug(slug).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = client.ShortLink.Delete().Where(shortlink.TenantIDIn(owner, other)).Exec(ctx)
		_ = client.Tenant.DeleteOneID(owner).Exec(ctx)
		_ = client.Tenant.DeleteOneID(other).Exec(ctx)
		_ = client.Close()
	})

	svc := NewService(client, zap.NewNop(), "")
	link, err := svc.Create(ctx, CreateInput{TenantID: owner, TargetURL: "https://example.com/offer"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := svc.Resolve(ctx, link.Code, ""); err != nil || got != "https://example.com/offer" {
		t.Fatalf("app host: %q, %v", got, err)
	}
	if got, err := svc.Resolve(ctx, link.Code, ownerSlug); err != nil || got != "https://example.com/offer" {
		t.Fatalf("owner's domain: %q, %v", got, err)
	}
	if _, err := svc.Resolve(ctx, link.Code, otherSlug); !errors.Is(err, ErrOtherTenant) {
		t.Fatalf("other tenant's domain: %v, want ErrOtherTenant", err)
	}
}
