package salesplay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

var types = []string{"flp", "restaurant", "retail", "ecommerce", "salon", "pharmacy", "hospitality", "services", "saas", "generic", ""}

// Every business type can close every kind of question, each form says what the visitor gets and
// what the business must then do, and nothing in it is a pressure trick or a health promise.
func TestDefaultsCoverEveryTypeAndTopic(t *testing.T) {
	for _, bt := range types {
		p := Default(bt)
		covered := map[string]bool{}
		for _, s := range p.Steps {
			for _, topic := range s.Topics {
				covered[topic] = true
			}
			if s.Key == "call" {
				continue // a call has its own page, not a form
			}
			if s.Goal == "" || s.Title == "" || s.Benefit == "" || s.Button == "" || s.ToDo == "" || s.Ask.Name == "" || s.Ask.Label == "" || !strings.Contains(s.Done, "{phone}") {
				t.Errorf("%s/%s is incomplete: %+v", bt, s.Key, s)
			}
			if p.ToDo(s.Key) != s.ToDo {
				t.Errorf("%s/%s: to do = %q", bt, s.Key, p.ToDo(s.Key))
			}
		}
		for _, topic := range []string{TopicBuy, TopicAdvice, TopicBusiness} {
			if !covered[topic] {
				t.Errorf("%q has no step for %s", bt, topic)
			}
		}
		raw, _ := json.Marshal(p)
		text := strings.ToLower(string(raw))
		for _, bad := range []string{"hurry", "last chance", "only today", "limited", "guarantee", "cure", "financial freedom", "illness", "which condition", "\u2014"} {
			if strings.Contains(text, bad) {
				t.Errorf("%q says %q", bt, bad)
			}
		}
	}
	for _, bt := range []string{"flp", "pharmacy"} {
		if !strings.Contains(string(mustJSON(Default(bt))), `"`+TopicHealth+`"`) {
			t.Errorf("%s has no step for a health question", bt)
		}
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// The owner's charges (2026-12-31) stand in the Forever play and in the knowledge text made of it.
func TestForeverDelivery(t *testing.T) {
	text := Default("flp").DeliveryText()
	for _, want := range []string{"every part of Kenya", "Uganda and Tanzania", "Wells Fargo", "Guardian (", "about KES 350", "Easy Coach (", "Ena Coach (", "about KES 300",
		"G4S (countrywide): about KES 490", "KES 200 to 500", "Kisumu"} {
		if !strings.Contains(text, want) {
			t.Errorf("delivery text lacks %q:\n%s", want, text)
		}
	}
	for _, c := range Default("flp").Couriers {
		if c.Name == "Guardian" && strings.Contains(strings.Join(c.Towns, ","), "Mombasa") {
			t.Error("Guardian's published routes do not reach Mombasa")
		}
	}
	if d := Default("retail"); d.Delivery != "" || len(d.Couriers) > 0 {
		t.Error("nothing is assumed about how another business delivers")
	}
}

func testDB(t *testing.T) *ent.Client {
	t.Helper()
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// A business stores only what it changed: the rest follows the default, and a value set back to the
// inherited one is not stored. Steps the platform set are kept through a save.
func TestSaveKeepsInheriting(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("SP").SetSlug("sp-" + tid.String()).SetBusinessType("flp").ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	def := Default("flp")
	own, story := "Free delivery in Kisumu town on Fridays.", []Proof{{Text: " Mary from Kisumu joined in 2024. ", URL: "https://example.com/mary"}, {Text: ""}}
	if err := Save(ctx, db, tid, "flp", Own{Delivery: &own, Couriers: &def.Couriers, Proof: &story}); err != nil {
		t.Fatal(err)
	}
	p := Load(ctx, db, tid, "flp")
	if p.Delivery != own || len(p.Couriers) != len(def.Couriers) || len(p.Proof) != 1 || p.Proof[0].Text != "Mary from Kisumu joined in 2024." || len(p.Steps) != len(def.Steps) {
		t.Fatalf("play = %+v", p)
	}
	if raw := svcconfig.TenantValue(ctx, db, tid, Key); strings.Contains(raw, "couriers") {
		t.Fatalf("the inherited couriers were copied: %s", raw)
	}
	if err := Save(ctx, db, tid, "flp", Own{Delivery: &def.Delivery, Proof: &def.Proof}); err != nil {
		t.Fatal(err)
	}
	if raw := svcconfig.TenantValue(ctx, db, tid, Key); raw != "" {
		t.Fatalf("a business back on the default still stores %s", raw)
	}

	long := strings.Repeat("a", MaxDelivery+1)
	bad := []Proof{{Text: "x", URL: "http://example.com"}}
	for _, o := range []Own{{Delivery: &long}, {Proof: &bad}} {
		if err := Save(ctx, db, tid, "flp", o); !errors.Is(err, ErrInvalid) {
			t.Errorf("saved %+v: %v", o, err)
		}
	}
	// A broken row never takes the default away.
	if err := svcconfig.SetTenant(ctx, db, tid, Key, `{"couriers":"none","delivery":7}`, ""); err != nil {
		t.Fatal(err)
	}
	if p := Load(ctx, db, tid, "flp"); p.Delivery != def.Delivery || len(p.Couriers) != len(def.Couriers) {
		t.Fatalf("a broken row changed the play: %+v", p)
	}
}
