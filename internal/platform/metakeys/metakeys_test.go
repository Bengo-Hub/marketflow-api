package metakeys

import (
	"context"
	"database/sql"
	"os"
	"reflect"
	"sync"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func openDB(t *testing.T) *ent.Client {
	t.Helper()
	dsn := os.Getenv("MF_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MF_TEST_POSTGRES_DSN not set")
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, conn)))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func row(t *testing.T, db *ent.Client, meta map[string]any) (uuid.UUID, func() map[string]any) {
	t.Helper()
	ctx, id := context.Background(), uuid.New()
	if err := db.Tenant.Create().SetID(id).SetName("K " + id.String()).SetSlug("k-" + id.String()).SetMetadata(meta).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(id).Exec(ctx) })
	return id, func() map[string]any {
		ten, err := db.Tenant.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return ten.Metadata
	}
}

func TestSetWritesOnlyItsKeys(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	id, now := row(t, db, map[string]any{"a": 1, "b": "stays", "it's": true})
	set, err := Set(map[string]any{"a": nil, "it's": nil, "c": map[string]any{"x": []string{"1"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Other columns may change in the same statement, and the row that comes back is the new one.
	saved, err := db.Tenant.UpdateOneID(id).SetName("New").Modify(set).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"b": "stays", "c": map[string]any{"x": []any{"1"}}}
	if got := now(); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(saved.Metadata, want) || saved.Name != "New" {
		t.Fatalf("stored %v, returned %v (%s)", got, saved.Metadata, saved.Name)
	}
	if _, err := Set(map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("a value that is no JSON must be refused")
	}
}

func TestSetInKeepsTheOtherNotesOfThePlatform(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	id, now := row(t, db, map[string]any{"google": map[string]any{"name": "Spring", "error": "old"}, "launch": "x", "tiktok": "no object"})
	for key, patch := range map[string]map[string]any{
		"google": {"campaign": "c1", "error": nil},
		"tiktok": {"draft": true},
		"meta":   {"new": 1},
	} {
		set, err := SetIn(key, patch)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Tenant.UpdateOneID(id).Modify(set).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]any{"launch": "x", "google": map[string]any{"name": "Spring", "campaign": "c1"},
		"tiktok": map[string]any{"draft": true}, "meta": map[string]any{"new": float64(1)}}
	if got := now(); !reflect.DeepEqual(got, want) {
		t.Fatalf("metadata = %v", got)
	}
}

// Many writers at once on one row: with a read, a change and a write of the whole map most of
// these keys and counts were lost.
func TestWritersAtTheSameTimeLoseNothing(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	id, now := row(t, db, map[string]any{"replies": "not a number"})
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, 2*writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set, err := Set(map[string]any{string(rune('a' + i)): i})
			if err == nil {
				err = db.Tenant.UpdateOneID(id).Modify(set).Exec(ctx)
			}
			errs <- err
			errs <- db.Tenant.UpdateOneID(id).Modify(Count("replies", 1)).Exec(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := now(); len(got) != writers+1 || got["replies"] != float64(writers) {
		t.Fatalf("metadata = %v", got)
	}
}
