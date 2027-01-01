package shop

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

// product is one product block as the shop writes it (read 2026-12-31).
func product(code, name, price string, out bool) string {
	stock := `<a href="/retail/shop/shopping.do?task=viewProductDetail&amp;itemCode=` + code + `">More Info &gt; &gt;</a>`
	if out {
		stock = `<span class="warning">OUT OF STOCK</span>`
	}
	return `<td><a href="/retail/shop/shopping.do?task=viewProductDetail&amp;itemCode=` + code + `" class="orderlink">` + name + `</a></td>
	<td class="disclaimer">
	  Item &#035;
	  <span style="text-decoration: inherit;">` + code + `</span>

	  <br/>
	  ` + price + ` KES<br />
	  ` + stock + `
	  <br /></td>`
}

func TestParse(t *testing.T) {
	page := "<html>" + product("354", "KIDS", "2,414", true) + product("555", "INFINITE FIRMING SERUM", "7,564", false) +
		product("028", "Toothgel", "1,372.50", false) + `<a class="orderlink">No price</a> Item &#035; <span>999</span></html>`
	items := parse(page, "NutritionalSupplements", time.Now())
	if len(items) != 3 {
		t.Fatalf("items = %+v", items)
	}
	// The catalogue's name wins over the shop's capitals; an unknown one is written normally.
	if a := items[0]; a.Name != "Forever Kids" || !a.OutOfStock || a.Label() != "KES 2,414" {
		t.Errorf("kids = %+v %s", a, a.Label())
	}
	if b := items[1]; b.Name != "Infinite Firming Serum" || b.OutOfStock || b.Label() != "KES 7,564" {
		t.Errorf("serum = %+v %s", b, b.Label())
	}
	if c := items[2]; c.Label() != "KES 1,372.50" {
		t.Errorf("label = %s", c.Label())
	}
	if l := (Item{Price: 850, Currency: "KES"}).Label(); l != "KES 850" {
		t.Errorf("small price = %s", l)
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

// A run stores what it read; a category that fails is tried three times and keeps its earlier
// prices; a store that answers with nothing changes nothing; old prices are not told to anyone.
func TestPriced(t *testing.T) {
	gel := map[string]any{"name": "Gel", "flp_item_code": "061"}
	list := []any{gel, map[string]any{"name": "Lips", "flp_item_code": "022", "price_label": "KES 500 this week"},
		map[string]any{"name": "Course"}, "odd"}
	prices := map[string]Item{"061": {Price: 2374, Currency: "KES", OutOfStock: true}, "022": {Price: 563, Currency: "KES"}}
	got := Priced(list, prices).([]any)
	if first := got[0].(map[string]any); first["price_label"] != "KES 2,374" || first["out_of_stock"] != true {
		t.Errorf("the shop's price: %v", first)
	}
	if own := got[1].(map[string]any); own["price_label"] != "KES 500 this week" || own["out_of_stock"] != nil {
		t.Errorf("the business's own price stays: %v", own)
	}
	if other := got[2].(map[string]any); other["price_label"] != nil || got[3] != "odd" {
		t.Errorf("what the shop does not sell stays as it is: %v, %v", other, got[3])
	}
	if gel["price_label"] != nil {
		t.Error("the shared list was changed")
	}
	if Priced(nil, prices) != nil || len(Priced(list, nil).([]any)) != 4 {
		t.Error("no list or no prices: nothing changes")
	}
}

func TestRefreshKeepsWhatCouldNotBeRead(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	const store = "TST"
	t.Cleanup(func() { _, _ = db.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(keyPrefix + store)).Exec(ctx) })

	var mode atomic.Value
	mode.Store("ok")
	var bee atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("store") != store {
			t.Errorf("store = %q", r.URL.RawQuery)
		}
		cat, m := r.URL.Query().Get("categoryName"), mode.Load().(string)
		switch {
		case m == "empty":
			_, _ = w.Write([]byte("<html>We have moved</html>"))
		case cat == "BeeProducts" && m == "bee down":
			bee.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case cat == "BeeProducts":
			_, _ = w.Write([]byte(product("026", "Bee Pollen", "2,414", false)))
		case cat == "PersonalCare" && m == "bee down":
			_, _ = w.Write([]byte(product("028", "Toothgel", "1,400", false)))
		case cat == "PersonalCare":
			_, _ = w.Write([]byte(product("028", "Toothgel", "1,372", false) + product("061", "Gelly", "2,374", false)))
		}
	}))
	defer srv.Close()
	r := Reader{Base: srv.URL, Pause: time.Millisecond}

	if n, err := r.Refresh(ctx, db, store); err != nil || n != 3 {
		t.Fatalf("first run: %d %v", n, err)
	}
	mode.Store("bee down")
	if n, err := r.Refresh(ctx, db, store); n != 1 || err == nil || !strings.Contains(err.Error(), "BeeProducts") {
		t.Fatalf("second run: %d %v", n, err)
	}
	if bee.Load() != tries {
		t.Fatalf("the failing page was asked %d times", bee.Load())
	}
	got := Load(ctx, db, store)
	if got["028"].Price != 1400 || got["026"].Price != 2414 {
		t.Fatalf("prices = %+v", got)
	}
	if _, ok := got["061"]; ok {
		t.Fatal("a product gone from a page that was read must go")
	}
	mode.Store("empty")
	if _, err := r.Refresh(ctx, db, store); !errors.Is(err, ErrNoPrices) {
		t.Fatalf("an empty shop: %v", err)
	}
	if len(Load(ctx, db, store)) != 2 {
		t.Fatal("an empty answer must not wipe the prices")
	}

	// Older than the limit: kept in the row, told to nobody.
	db.ServiceConfig.Update().Where(serviceconfig.ConfigKey(keyPrefix + store)).
		SetConfigValue(`[{"code":"028","name":"Toothgel","category":"PersonalCare","price":1400,"currency":"KES","read_at":"2026-01-01T00:00:00Z"}]`).ExecX(ctx)
	if old := Load(ctx, db, store); len(old) != 0 {
		t.Fatalf("an old price was given: %+v", old)
	}
}
