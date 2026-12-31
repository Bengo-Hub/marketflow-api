package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/flp/shop"
)

// Each store in use is read once per period, however many distributors sell from it, and only by
// the replica that holds the claim.
func TestShopPricesReadsEachStoreOnce(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	for _, store := range []string{"TSW", "TSW", "TSV"} {
		tid := seedTenant(t, db, "shop")
		db.Tenant.UpdateOneID(tid).SetBusinessType("flp").SetStatus("active").SetFlpStoreCode(store).ExecX(ctx)
	}
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.ConfigKeyIn("flp.shop_prices.TSW", "flp.shop_prices.TSV")).Exec(ctx)
	})
	asked := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("categoryName") == "PersonalCare" {
			asked[r.URL.Query().Get("store")]++
			_, _ = w.Write([]byte(`<a class="orderlink">Toothgel</a> Item &#035; <span>028</span> <br/> 1,372 KES<br />`))
		}
	}))
	defer srv.Close()
	j := NewShopPrices(db, zap.NewNop())
	j.reader = shop.Reader{Base: srv.URL, Pause: time.Millisecond}
	held := map[string]bool{}
	claim := func(_ context.Context, key string, _ time.Duration) bool {
		store := key[strings.LastIndex(key, ":")+1:]
		if !slices.Contains([]string{"TSW", "TSV"}, store) || held[store] {
			return false // stores of other businesses in the shared test database
		}
		held[store] = true
		return true
	}
	j.tick(ctx, claim)
	j.tick(ctx, claim)
	if asked["TSW"] != 1 || asked["TSV"] != 1 {
		t.Fatalf("asked = %v", asked)
	}
	if p := shop.Load(ctx, db, "TSW")["028"]; p.Label() != "KES 1,372" {
		t.Fatalf("price = %+v", p)
	}
}
