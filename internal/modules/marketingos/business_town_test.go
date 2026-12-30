package marketingos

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
)

func TestTownOf(t *testing.T) {
	for in, want := range map[string]string{
		"Reinsurance Plaza, 4th floor, Nairobi CBD": "Nairobi",
		"Oginga Odinga Street, Kisumu, Kenya":       "Kisumu",
		"Moi Avenue, Thika Town, 01000":             "Thika",
		"Shop 4\nMarket Road\nEldoret":              "Eldoret",
		"Tom Mboya Street":                          "", // a street alone names no town
		"P.O. Box 123, Kenya":                       "",
		"":                                          "",
	} {
		if got := townOf(in); got != want {
			t.Errorf("townOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// The outlet's city wins, then the profile's own city, then the town in either address. A business
// that filled in its MarketFlow profile alone (2026-12-28) gets its town too, also while auth-api
// does not answer.
func TestBusinessTownFallsBackToTheProfile(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", publicLinkDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Town " + tid.String()[:8]).SetSlug("town-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })

	var facts AccountFacts
	var down error
	svc := NewService(db, nil, zap.NewNop()).WithAccountFacts(func(context.Context, string) (AccountFacts, error) { return facts, down })
	profile := func(m map[string]any) { db.Tenant.UpdateOneID(tid).SetMetadata(m).ExecX(ctx) }
	check := func(name, want string) {
		t.Helper()
		if got := svc.BusinessTown(ctx, tid); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}

	check("nothing known", "")
	profile(map[string]any{"business_address": "Reinsurance Plaza, 4th floor, Nairobi CBD"})
	check("the profile's address", "Nairobi")
	facts = AccountFacts{Address: "Oginga Odinga Street, Kisumu"}
	check("the outlet's address", "Kisumu")
	profile(map[string]any{"business_city": "Nakuru Town", "business_address": "Moi Avenue, Nairobi"})
	check("the profile's city", "Nakuru")
	facts.City = "Mombasa"
	check("the outlet's city", "Mombasa")
	down = errors.New("auth-api does not answer")
	check("auth-api down", "Nakuru")
}

// The name on the business's own page wins over the account's, which often is the owner's own name:
// on 2026-12-30 the chat greeted visitors with it. A business without a name of its own gets the account's.
func TestBusinessFactsKeepThePublicName(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", publicLinkDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	slug := "name-" + tid.String()
	db.Tenant.Create().SetID(tid).SetName("Amani Aloe").SetSlug(slug).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })

	svc := NewService(db, nil, zap.NewNop()).WithAccountFacts(func(context.Context, string) (AccountFacts, error) {
		return AccountFacts{Name: "Amani Example", Phone: "+254700000000"}, nil
	})
	check := func(name, want string) {
		t.Helper()
		got, err := svc.BusinessFacts(ctx, tid)
		if err != nil || got.Name != want || got.Phone != "+254700000000" {
			t.Errorf("%s: name %q phone %q err %v, want name %q", name, got.Name, got.Phone, err, want)
		}
	}
	check("own name", "Amani Aloe")
	db.Tenant.UpdateOneID(tid).SetName(slug).ExecX(ctx)
	check("only the slug", "Amani Example")
}
