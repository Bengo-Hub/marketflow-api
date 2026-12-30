package metalock

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

func TestNoteAndSince(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"
	}
	raw, err := sql.Open("pgx", dsn)
	if err != nil || raw.Ping() != nil {
		t.Skip("no local database")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, raw)))
	defer db.Close()
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Lock test").SetSlug("lock-" + tid.String()[:8]).SaveX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType("meta_ad_account").SetPlatform("meta").SetExternalID("act_1").
		SetStatus("active").SetDisplayName("Ads").SetMetadata(map[string]any{"currency": "KES"}).SaveX(ctx)
	defer func() {
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	}()
	locked := fmt.Errorf("meta delete: %w", &meta.GraphError{Status: 200, Code: 31, Message: "authenticate your account"})
	for i, step := range []struct {
		answer error
		want   bool
	}{{nil, false}, {locked, true}, {errors.New("meta: 500"), true}, {nil, false}} {
		if err := Note(ctx, db, a.ID, step.answer); err != nil {
			t.Fatal(err)
		}
		got := db.ConnectedAccount.GetX(ctx, a.ID)
		if _, is := Since(got, time.Now()); is != step.want || got.Metadata["currency"] != "KES" {
			t.Fatalf("step %d: locked %v, metadata %v", i, is, got.Metadata)
		}
	}
	// The missing WhatsApp number is its own note next to the lock.
	if err := errors.Join(Set(ctx, db, a.ID), SetNoWhatsApp(ctx, db, a.ID)); err != nil {
		t.Fatal(err)
	}
	if got := db.ConnectedAccount.GetX(ctx, a.ID); !NoWhatsApp(got, time.Now()) || NoWhatsApp(got, time.Now().Add(8*24*time.Hour)) {
		t.Fatalf("missing WhatsApp number: %v", got.Metadata)
	}
	if err := ClearNoWhatsApp(ctx, db, a.ID); err != nil {
		t.Fatal(err)
	}
	got := db.ConnectedAccount.GetX(ctx, a.ID)
	if _, locked := Since(got, time.Now()); NoWhatsApp(got, time.Now()) || !locked {
		t.Fatalf("the two notes are mixed up: %v", got.Metadata)
	}
	old := &ent.ConnectedAccount{Metadata: map[string]any{key: time.Now().Add(-8 * 24 * time.Hour).Format(time.RFC3339)}}
	if _, is := Since(old, time.Now()); is {
		t.Fatal("an answer of eight days ago still counts")
	}
}
