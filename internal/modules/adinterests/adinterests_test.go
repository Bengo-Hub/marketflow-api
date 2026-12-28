package adinterests

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

const testDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

// fakes are marketflow-ai's writer and Meta's interest search.
type fakes struct {
	words            []string
	offer            atomic.Value // the offer the writer was told about
	writes, searches atomic.Int32
	metaDown         atomic.Bool
}

func (f *fakes) finder(t *testing.T, db *ent.Client) *Finder {
	t.Helper()
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.writes.Add(1)
		var in struct {
			Field string            `json:"field"`
			Form  map[string]string `json:"form"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Field != Field {
			t.Errorf("writer asked for %q", in.Field)
		}
		f.offer.Store(in.Form["offer"])
		_ = json.NewEncoder(w).Encode(map[string]any{"items": f.words})
	}))
	t.Cleanup(ai.Close)
	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.searches.Add(1)
		if f.metaDown.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"down","code":1}}`))
			return
		}
		switch q := r.URL.Query(); {
		case !strings.HasSuffix(r.URL.Path, "/search") || q.Get("type") != "adinterest":
			t.Errorf("unexpected read %s", r.URL)
		case strings.EqualFold(q.Get("q"), "Oral hygiene"):
			_, _ = w.Write([]byte(`{"data":[{"id":"1","name":"Oral hygiene"}]}`))
		case strings.EqualFold(q.Get("q"), "Skin care"):
			_, _ = w.Write([]byte(`{"data":[{"id":"7","name":"Skin care clinics"},{"id":"2","name":"Skin care (cosmetics)"}]}`))
		case strings.EqualFold(q.Get("q"), "Aloe"):
			_, _ = w.Write([]byte(`{"data":[{"id":"3","name":"Aloe Blacc (musician)"}]}`)) // another subject
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(graph.Close)
	return &Finder{DB: db, Meta: meta.NewClient("v27.0").WithBaseURL(graph.URL), Logger: zap.NewNop(),
		Writer: &fieldsuggest.Client{URL: ai.URL, Key: "k", HTTP: ai.Client(), Sleep: func(context.Context, time.Duration) {}}}
}

func version(t *testing.T, db *ent.Client, title string, offering map[string]any) *ent.CreativeVersion {
	t.Helper()
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Interests").SetSlug("in-" + tid.String()).ExecX(ctx)
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle(title).SetOffering(offering).SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video_ad").SetFormat("9:16").
		SetStatus("approved").SetMetadata(map[string]any{"meta_ad_text": "Kept words"}).SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantIDEQ(tid)).Exec(ctx)
		_ = db.CreativeBrief.DeleteOneID(b.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	return v
}

func testDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Only interests Meta lists under the written name are kept, once, on the version, next to what the
// version already holds. The second reader asks nobody.
func TestInterestsAreFoundOnceAndKept(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	v := version(t, db, "Toothgel", map[string]any{"name": "Bright Toothgel", "description": "Fluoride-free toothgel"})
	fk := &fakes{words: []string{"Oral hygiene", "Skin care", "Aloe", "oral hygiene", "Unknown thing"}}
	f := fk.finder(t, db)

	got := f.For(ctx, v, "tok")
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
		t.Fatalf("interests %+v", got)
	}
	if offer := fk.offer.Load(); offer != "Bright Toothgel: Fluoride-free toothgel" {
		t.Fatalf("the writer was told %q", offer)
	}
	fresh := db.CreativeVersion.GetX(ctx, v.ID)
	if fresh.Metadata["meta_ad_text"] != "Kept words" {
		t.Fatalf("another key was lost: %+v", fresh.Metadata)
	}
	writes, searches := fk.writes.Load(), fk.searches.Load()
	if again := f.For(ctx, fresh, "tok"); len(again) != 2 || fk.writes.Load() != writes || fk.searches.Load() != searches {
		t.Fatalf("the second reader asked again: %+v", again)
	}
}

// Nothing is kept when Meta answered no search, so the next reader tries again; the switch and a
// missing token ask nobody, and a brief without an offering is named by its title.
func TestInterestsNotFoundNow(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	v := version(t, db, "Fluoride-free toothgel poster", map[string]any{})
	fk := &fakes{words: []string{"Oral hygiene"}}
	f := fk.finder(t, db)

	if (*Finder)(nil).For(ctx, v, "tok") != nil || f.For(ctx, v, "") != nil || fk.writes.Load() != 0 {
		t.Fatal("no finder or no token asks nobody")
	}
	fk.metaDown.Store(true)
	if got := f.For(ctx, v, "tok"); got != nil {
		t.Fatalf("Meta down: %+v", got)
	}
	if offer := fk.offer.Load(); offer != "Fluoride-free toothgel poster" {
		t.Fatalf("a brief without an offering is named by its title, got %q", offer)
	}
	if _, kept := Kept(db.CreativeVersion.GetX(ctx, v.ID)); kept {
		t.Fatal("an unanswered search was kept")
	}
	fk.metaDown.Store(false)
	if err := svcconfig.SetTenant(ctx, db, v.TenantID, Key, "off", "test"); err != nil {
		t.Fatal(err)
	}
	if f.For(ctx, v, "tok") != nil {
		t.Fatal("the switch is off")
	}
	if err := svcconfig.SetTenant(ctx, db, v.TenantID, Key, "on", "test"); err != nil {
		t.Fatal(err)
	}
	if got := f.For(ctx, v, "tok"); len(got) != 1 {
		t.Fatalf("found on the next try: %+v", got)
	}
}
