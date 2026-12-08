package presence

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

const testDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

func testDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	admin, err := sql.Open("pgx", testDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := admin.Ping(); err != nil {
		_ = admin.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	ctx := context.Background()
	schema := "presence_" + uuid.NewString()[:8]
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close()
	})
	sqlDB, err := sql.Open("pgx", testDSN+"&search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	if err := db.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	return db
}

// fakePage is a Facebook Page that keeps what it is sent, except the fields it quietly refuses.
type fakePage struct {
	have    map[string]string
	refuse  map[string]bool
	reads   int
	writes  int
	failAll error
}

func (f *fakePage) Read(context.Context, uuid.UUID, Target) (map[string]string, error) {
	f.reads++
	if f.failAll != nil {
		return nil, f.failAll
	}
	out := map[string]string{}
	for k, v := range f.have {
		out[k] = v
	}
	return out, nil
}

func (f *fakePage) Write(_ context.Context, _ uuid.UUID, _ Target, want Desired, fields []string) error {
	f.writes++
	for _, k := range fields {
		if !f.refuse[k] {
			f.have[k] = want.Values[k]
		}
	}
	return nil
}

func seed(t *testing.T, db *ent.Client) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Loaf").SetSlug("loaf-" + tid.String()[:6]).SetMetadata(map[string]any{}).SaveX(ctx)
	db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("facebook_page").SetExternalID("9").
		SetDisplayName("Loaf").SetTokenCiphertext("x").SetStatus("active").SaveX(ctx)
	b := ReadBios(&ent.Tenant{Metadata: map[string]any{}})
	_ = b.Approve(Short, "Fresh bread in Busia", "u", time.Now())
	_ = b.Approve(Long, "We bake every morning.", "u", time.Now())
	if err := saveBios(ctx, db, tid, b); err != nil {
		t.Fatal(err)
	}
	return tid
}

func TestPushReadsBackAndRecords(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	tid := seed(t, db)
	page := &fakePage{have: map[string]string{"about": "old", "description": "old", "phone": "254712345678"}, refuse: map[string]bool{"description": true}}
	s := &Service{DB: db, Remotes: map[string]Remote{Facebook: page}, Sleep: func(context.Context, time.Duration) {},
		Identity: func(context.Context, *ent.Tenant) (Identity, error) {
			return Identity{Name: "Loaf", Phone: "0712 345 678", Website: "https://loaf.example.com"}, nil
		}}
	rec, err := s.Check(ctx, tid, "facebook_page:9")
	if err != nil || len(rec.Diffs) != 3 { // about, description, website (the phone matches)
		t.Fatalf("check %+v %v", rec, err)
	}
	rec, err = s.Push(ctx, tid, "facebook_page:9", []string{"about", "description"}, "user:1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Push == nil || rec.Push.Confirmed || len(rec.Push.Unconfirmed) != 1 || rec.Push.Unconfirmed[0] != "description" {
		t.Fatalf("the quietly refused field must show as not landed: %+v", rec.Push)
	}
	if page.have["about"] != "Fresh bread in Busia" || page.have["website"] != "" {
		t.Fatalf("only the chosen fields go: %v", page.have)
	}
	got := Records(db.Tenant.GetX(ctx, tid))["facebook_page:9"]
	if got.Push == nil || got.Push.By != "user:1" || len(got.Diffs) != 2 {
		t.Fatalf("stored %+v", got)
	}
	// auth-api down: nothing is compared or pushed.
	s.Identity = func(context.Context, *ent.Tenant) (Identity, error) { return Identity{}, errors.New("down") }
	if _, err := s.Push(ctx, tid, "facebook_page:9", nil, "user:1"); !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("auth-api down: %v", err)
	}
}

func TestJobBudgetAndAutosync(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	tid := seed(t, db)
	seed(t, db)
	page := &fakePage{have: map[string]string{"about": "old"}}
	s := &Service{DB: db, Remotes: map[string]Remote{Facebook: page}, Sleep: func(context.Context, time.Duration) {},
		Identity: func(context.Context, *ent.Tenant) (Identity, error) { return Identity{Name: "Loaf"}, nil },
		Gate:     func(context.Context, uuid.UUID, string) bool { return true }}
	j := &Job{Svc: s, Logger: zap.NewNop()}
	if err := svcconfig.SetPlatform(ctx, db, KeyMaxCalls, "1", "test"); err != nil {
		t.Fatal(err)
	}
	if checked, pushed, calls := j.RunOnce(ctx); checked != 1 || pushed != 0 || calls != 1 {
		t.Fatalf("budget 1: checked %d pushed %d calls %d", checked, pushed, calls)
	}
	// With the budget raised, the setting on and the feature granted, differences are pushed.
	if err := svcconfig.SetPlatform(ctx, db, KeyMaxCalls, "50", "test"); err != nil {
		t.Fatal(err)
	}
	if err := svcconfig.SetTenant(ctx, db, tid, KeyAutosync, "on", "test"); err != nil {
		t.Fatal(err)
	}
	page.reads, page.writes = 0, 0
	if _, pushed, _ := j.RunOnce(ctx); pushed != 1 || page.writes != 1 {
		t.Fatalf("autosync pushed %d (writes %d), want one business", pushed, page.writes)
	}
	// A failing platform is tried three times, then given up and recorded.
	page.failAll = &OrderingError{Msg: "network"}
	if rec, err := s.Check(ctx, tid, "facebook_page:9"); err != nil || rec.Error == "" {
		t.Fatalf("give up: %+v %v", rec, err)
	}
}
