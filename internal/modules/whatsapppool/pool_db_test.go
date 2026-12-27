package whatsapppool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/flp"
)

func openDB(t *testing.T) *ent.Client {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil || db.Ping() != nil {
		t.Skip("postgres unreachable")
	}
	c := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestResolveOffersOnlyForeverBusinessesThatKnowThePhone(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("7%08d", time.Now().UnixNano()%100000000)
	seed := func(name, businessType string, withLead bool) uuid.UUID {
		id := uuid.New()
		if _, err := db.Tenant.Create().SetID(id).SetName(name + id.String()).SetSlug(id.String()).SetBusinessType(businessType).Save(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.Lead.Delete().Where(lead.TenantID(id)).Exec(ctx)
			_ = db.Tenant.DeleteOneID(id).Exec(ctx)
		})
		if withLead {
			if _, err := db.Lead.Create().SetTenantID(id).SetSource("website_contact").SetLeadType("customer").SetPhone("+254" + suffix).Save(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	mine := seed("Knows ", flp.BusinessType, true)
	other := seed("Stranger ", flp.BusinessType, false)
	seed("Shop ", "retail", true)
	person := "Zuhura " + letters(other)
	down := false
	dir := func() *Directory {
		return &Directory{DB: db, Log: zap.NewNop(), Accounts: func(context.Context) (map[uuid.UUID]account, error) {
			if down {
				return nil, errors.New("auth-api down")
			}
			return map[uuid.UUID]account{other: {Name: "Stranger Ltd", People: []string{person}}}, nil
		}}
	}

	got, err := Resolve(ctx, dir(), "254"+suffix, "hello", "")
	if err != nil || got.TenantID != nil || got.Named || len(got.Matches) != 1 || got.Matches[0].TenantID != mine {
		t.Fatalf("offer: %+v %v", got, err)
	}
	picked := func(what, text, reply string) {
		t.Helper()
		got, err := Resolve(ctx, dir(), "254"+suffix, text, reply)
		if err != nil || got.TenantID == nil || *got.TenantID != other || got.Name != person {
			t.Fatalf("%s: %+v %v", what, got, err)
		}
	}
	picked("pick", "", PickPrefix+other.String())
	picked("business name", "stranger "+other.String(), "")
	picked("owner name", "hi, may I talk to "+person, "")

	// With auth-api down the business's own name still works.
	down = true
	got, err = Resolve(ctx, dir(), "254"+suffix, "stranger "+other.String(), "")
	if err != nil || got.TenantID == nil || *got.TenantID != other {
		t.Fatalf("auth down: %+v %v", got, err)
	}
}

// letters turns an id into a surname no other test business has.
func letters(id uuid.UUID) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9':
			return 'g' + r - '0'
		case r == '-':
			return -1
		}
		return r
	}, id.String())
}

func TestAuthAccountsReadsEveryPage(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" || r.URL.Query().Get("use_case") != "fbo" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("after") == "" {
			fmt.Fprintf(w, `{"data":[{"tenant_id":%q,"business_name":"A","people":["Ann A"]}],"next":"x"}`, a)
			return
		}
		fmt.Fprintf(w, `{"data":[{"tenant_id":%q,"business_name":"B"}],"next":""}`, b)
	}))
	defer srv.Close()
	got, err := AuthAccounts(srv.URL, "k")(context.Background())
	if err != nil || len(got) != 2 || got[a].People[0] != "Ann A" || got[b].Name != "B" {
		t.Fatalf("got %+v %v", got, err)
	}
	if _, err := AuthAccounts(srv.URL, "wrong")(context.Background()); err == nil {
		t.Fatal("a refused read must be an error, not an empty list")
	}
}
