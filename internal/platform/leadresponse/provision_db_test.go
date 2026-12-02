package leadresponse

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
)

const testLeadResponseDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

func openTestDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testLeadResponseDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedTenant(t *testing.T, db *ent.Client, meta map[string]any) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	tid := uuid.New()
	b := db.Tenant.Create().SetID(tid).SetName("LR " + tid.String()).SetSlug("lr-" + tid.String())
	if meta != nil {
		b.SetMetadata(meta)
	}
	if _, err := b.Save(ctx); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(tid)).Exec(ctx)
		_, _ = db.Lead.Delete().Where(lead.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	return tid
}

// The default follow-up is inherited, never copied (owner, 2026-12-02): a tenant without its own
// lead.created sequence uses the platform template and gets no row; changing it makes exactly one
// row of its own even when several requests race; a tenant with its own sequence inherits nothing.
func TestFollowUpInheritedNeverCopied(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tpl, err := DefaultTemplate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if tpl == nil {
		home := seedTenant(t, db, nil)
		if tpl, err = db.NurtureSequence.Create().SetTenantID(home).SetScope("platform").SetName("Instant follow-up").
			SetTriggerEvent(TriggerLeadCreated).SetActive(true).
			SetSteps([]map[string]any{{"delay_hours": 0, "channel": "email", "subject": "Hi", "body": "Hello"}}).
			SetMetadata(map[string]any{TemplateFlag: true, "platform_template": true}).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !IsDefault(tpl) {
		t.Fatal("the platform template is the default follow-up")
	}

	tid := seedTenant(t, db, nil)
	got, err := FollowUpFor(ctx, db, tid)
	if err != nil || got == nil || got.ID != tpl.ID {
		t.Fatalf("a tenant without its own follow-up inherits the template: %v %v", got, err)
	}
	if n, _ := db.NurtureSequence.Query().Where(nurturesequence.TenantID(tid)).Count(ctx); n != 0 {
		t.Fatalf("inheriting made %d rows", n)
	}

	mine := []map[string]any{{"delay_hours": 0, "channel": "email", "subject": "Our words", "body": "Hi"}}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Customise(ctx, db, tid, mine); err != nil {
				t.Errorf("customise: %v", err)
			}
		}()
	}
	wg.Wait()
	rows, err := db.NurtureSequence.Query().Where(nurturesequence.TenantID(tid), nurturesequence.ScopeEQ("tenant")).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !IsDefaultCopy(rows[0]) || !IsDefault(rows[0]) || !sameSteps(rows[0].Steps, mine) {
		t.Fatalf("want one customised row with the tenant's steps, got %d", len(rows))
	}
	if got, _ := FollowUpFor(ctx, db, tid); got != nil {
		t.Fatal("a tenant with its own follow-up inherits nothing")
	}

	own := seedTenant(t, db, nil)
	if _, err := db.NurtureSequence.Create().SetTenantID(own).SetName("Mine").SetTriggerEvent(TriggerLeadCreated).
		SetActive(true).SetSteps([]map[string]any{}).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := FollowUpFor(ctx, db, own); err != nil || got != nil {
		t.Fatalf("a tenant with its own sequence inherits nothing: %v %v", got, err)
	}
}

func TestMarkContactedOnlyMovesNewLeads(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, nil)
	mk := func(status string) uuid.UUID {
		l, err := db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SetStatus(status).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return l.ID
	}
	fresh, won := mk("new"), mk("converted")
	at := time.Now().UTC().Truncate(time.Second)
	if ok, err := MarkContacted(ctx, db, tid, fresh, at); err != nil || !ok {
		t.Fatalf("new lead: %v %v", ok, err)
	}
	if ok, _ := MarkContacted(ctx, db, tid, fresh, at.Add(time.Hour)); ok {
		t.Fatal("second call must not change it again")
	}
	if ok, _ := MarkContacted(ctx, db, tid, won, at); ok {
		t.Fatal("a converted lead must stay converted")
	}
	if ok, _ := MarkContacted(ctx, db, uuid.New(), fresh, at); ok {
		t.Fatal("another tenant's id must not match")
	}
	l, _ := db.Lead.Get(ctx, fresh)
	if l.Status != "contacted" || l.ContactedAt == nil || !l.ContactedAt.Equal(at) {
		t.Fatalf("lead %s contacted_at %v", l.Status, l.ContactedAt)
	}
}

func TestEnsureStartedAtIsWrittenOnce(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	first, err := EnsureStartedAt(ctx, db, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	again, err := EnsureStartedAt(ctx, db, time.Now().Add(48*time.Hour))
	if err != nil || !again.Equal(first) {
		t.Fatalf("start moved: %s then %s (%v)", first, again, err)
	}
}
