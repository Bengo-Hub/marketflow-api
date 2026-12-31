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
	"github.com/bengobox/marketflow-api/internal/flp"
)

const publicLinkDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

func TestWebLink(t *testing.T) {
	for in, want := range map[string]string{
		"codevertexafrica.com":        "https://codevertexafrica.com",
		"http://shop.example.co.ke/a": "https://shop.example.co.ke/a",
		" https://x.example/ ":        "https://x.example/",
		"localhost":                   "",
		"ftp://files.example.com":     "",
		"":                            "",
		"javascript:alert(1)":         "",
	} {
		if got := webLink(in); got != want {
			t.Errorf("webLink(%q) = %q, want %q", in, got, want)
		}
	}
}

// The public link per tenant type (owner, 2026-12-07): the business's own website (auth-api, then
// the profile), else its storefront, else the /p/ page for a Forever tenant only.
func TestPublicLinkFollowsTheBusiness(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	admin, err := sql.Open("pgx", publicLinkDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := admin.Ping(); err != nil {
		_ = admin.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() }) // after the schema is dropped, which a defer would not wait for
	ctx := context.Background()
	schemaName := "plink_" + uuid.NewString()[:8]
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE") })
	sqlDB, err := sql.Open("pgx", publicLinkDSN+"&search_path="+schemaName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	if err := db.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}

	accounts := map[string]AccountFacts{}
	var authDown bool
	svc := NewService(db, nil, zap.NewNop()).WithAccountFacts(func(_ context.Context, slug string) (AccountFacts, error) {
		if authDown {
			return AccountFacts{}, errors.New("auth-api down")
		}
		return accounts[slug], nil
	})
	tenant := func(slug, businessType string, profileSite string) uuid.UUID {
		meta := map[string]any{}
		if profileSite != "" {
			meta["socials"] = map[string]any{"website": profileSite}
		}
		tn := db.Tenant.Create().SetID(uuid.New()).SetName(slug).SetSlug(slug).SetMetadata(meta)
		if businessType != "" {
			tn = tn.SetBusinessType(businessType)
		}
		return tn.SaveX(ctx).ID
	}
	const portal = "https://marketflow.example.com/"
	cases := []struct {
		name, slug, businessType, profile string
		account                           AccountFacts
		want, source                      string
		err                               error
	}{
		{name: "auth website wins over everything", slug: "codevertex", businessType: "services", profile: "https://old.example.com",
			account: AccountFacts{Website: "codevertexafrica.com", Storefront: "https://shop.example.com"}, want: "https://codevertexafrica.com", source: LinkWebsite},
		{name: "profile website when auth has none", slug: "urban", businessType: "restaurant", profile: "https://urbanloft.example.com",
			account: AccountFacts{Storefront: "https://shop.example.com"}, want: "https://urbanloft.example.com", source: LinkWebsite},
		{name: "storefront when there is no website", slug: "boi", businessType: "retail",
			account: AccountFacts{Storefront: "https://ordering.example.com/boi"}, want: "https://ordering.example.com/boi", source: LinkStorefront},
		{name: "a Forever tenant with nothing gets its /p/ page", slug: "fbo-jane", businessType: flp.BusinessType,
			want: "https://marketflow.example.com/p/fbo-jane", source: LinkFBOPage},
		{name: "a Forever tenant's own website still wins", slug: "fbo-site", businessType: flp.BusinessType,
			account: AccountFacts{Website: "https://jane.example.com"}, want: "https://jane.example.com", source: LinkWebsite},
		{name: "anyone else with nothing gets no link, never /p/", slug: "plain", businessType: "services", err: ErrNoPublicLink},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			accounts[c.slug] = c.account
			id := tenant(c.slug, c.businessType, c.profile)
			got, source, err := svc.PublicLink(ctx, id, portal)
			if !errors.Is(err, c.err) || got != c.want || source != c.source {
				t.Fatalf("got %q %q %v, want %q %q %v", got, source, err, c.want, c.source, c.err)
			}
		})
	}
	// With the funnel lookup wired, a business with no site goes to its newest lead page, before a
	// Forever tenant's /p/ page (action-link resolver, Phase 4).
	svc.WithFunnelLink(func(_ context.Context, t *ent.Tenant, base string) string {
		return base + "f/" + t.Slug + "-offer"
	})
	for slug, bt := range map[string]string{"plain-funnel": "services", "fbo-funnel": flp.BusinessType} {
		id := tenant(slug, bt, "")
		got, source, err := svc.PublicLink(ctx, id, portal)
		if err != nil || got != portal+"f/"+slug+"-offer" || source != LinkFunnel {
			t.Fatalf("%s: got %q %q %v, want the lead page", slug, got, source, err)
		}
	}
	svc.WithFunnelLink(nil)
	// auth-api down: an error, never a quiet fall to the /p/ page.
	authDown = true
	id := tenant("fbo-down", flp.BusinessType, "")
	if got, _, err := svc.PublicLink(ctx, id, portal); err == nil || got != "" {
		t.Fatalf("auth-api down: %q %v", got, err)
	}
}

// The reply link (owner, 2026-12-08): an FBO always gets /p/{distributor id}, then the website, then
// a storefront only for a business that sells, else nothing (the caller sends the booking page).
func TestReplyLinkOrder(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	admin, err := sql.Open("pgx", publicLinkDSN)
	if err != nil || admin.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	t.Cleanup(func() { _ = admin.Close() }) // after the schema is dropped, which a defer would not wait for
	ctx := context.Background()
	schemaName := "rlink_" + uuid.NewString()[:8]
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE") })
	sqlDB, err := sql.Open("pgx", publicLinkDSN+"&search_path="+schemaName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	if err := db.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	accounts := map[string]AccountFacts{}
	svc := NewService(db, nil, zap.NewNop()).WithAccountFacts(func(_ context.Context, slug string) (AccountFacts, error) {
		return accounts[slug], nil
	})
	mk := func(slug, businessType, distrib string) uuid.UUID {
		tn := db.Tenant.Create().SetID(uuid.New()).SetName(slug).SetSlug(slug).SetBusinessType(businessType)
		if distrib != "" {
			tn = tn.SetFboDistribID(distrib)
		}
		return tn.SaveX(ctx).ID
	}
	const portal = "https://marketflow.example.com"
	cases := []struct {
		name, slug, typ, distrib string
		account                  AccountFacts
		want, source             string
	}{
		{"FBO with a website still gets /p/ by distributor id", "jane", flp.BusinessType, "254000123456",
			AccountFacts{Website: "https://jane.example.com"}, portal + "/p/254000123456", LinkFBOPage},
		{"website first for everyone else", "codevertex", "saas", "",
			AccountFacts{Website: "codevertexafrica.com", Storefront: "https://ordering.example.com/codevertex", UseCases: []string{"retail"}},
			"https://codevertexafrica.com", LinkWebsite},
		{"a seller with no website gets its storefront", "boi", "retail", "",
			AccountFacts{Storefront: "https://ordering.example.com/boi", UseCases: []string{"Retail"}}, "https://ordering.example.com/boi", LinkStorefront},
		{"a business that does not sell never gets a storefront", "clinic", "services", "",
			AccountFacts{Storefront: "https://ordering.example.com/clinic", UseCases: []string{"hospital"}}, "", LinkNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			accounts[c.slug] = c.account
			got, source := svc.ReplyLink(ctx, mk(c.slug, c.typ, c.distrib), portal)
			if got != c.want || source != c.source {
				t.Fatalf("got %q %q, want %q %q", got, source, c.want, c.source)
			}
		})
	}
	// A seller whose plan has no online ordering, or no stock, gets no storefront link.
	svc.WithStorefrontCheck(func(context.Context, uuid.UUID) bool { return false })
	accounts["noshop"] = AccountFacts{Storefront: "https://ordering.example.com/noshop", UseCases: []string{"retail"}}
	if got, source := svc.ReplyLink(ctx, mk("noshop", "retail", ""), portal); got != "" || source != LinkNone {
		t.Fatalf("no ordering or stock: %q %q", got, source)
	}
}
