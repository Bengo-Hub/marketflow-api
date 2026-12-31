package marketingos

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/platform/salesplay"
)

// A Forever visitor's answer has today's prices of the store with the distributor's own order
// links, the couriers and the video; what the store has run out of is marked.
func TestFactsCarryShopPrices(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	db.Tenant.UpdateOneID(tid).SetBusinessType("flp").SetFboDistribID("254200099998").SetFlpStoreCode("TSM").SetCountry("KE").
		SetMetadata(map[string]any{"offerings": []any{
			map[string]any{"name": "Toothgel for the family", "flp_item_code": "028"},
			map[string]any{"name": "Gelly with my own price", "flp_item_code": "061", "price_label": "KES 2,500"},
		}}).ExecX(ctx)
	key := "flp.shop_prices.TSM"
	t.Cleanup(func() { _, _ = db.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(key)).Exec(ctx) })
	now := time.Now().UTC().Format(time.RFC3339)
	db.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(`[
		{"code":"028","name":"Forever Bright Toothgel","category":"PersonalCare","price":1372,"currency":"KES","read_at":"` + now + `"},
		{"code":"061","name":"Aloe Vera Gelly","category":"PersonalCare","price":2374,"currency":"KES","out_of_stock":true,"read_at":"` + now + `"}]`).ExecX(ctx)

	svc := NewService(db, nil, zap.NewNop()).WithPrivacy(func(*ent.Tenant) string { return "https://own.example/privacy" }).
		WithDeliveryAreas(func(context.Context, string) ([]FactArea, error) {
			t.Error("a distributor delivers with couriers, logistics is not asked")
			return nil, nil
		})
	got, err := svc.BusinessFacts(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Offerings[0].Price != "KES 1,372" || got.Offerings[0].OutOfStock || got.Offerings[1].Price != "KES 2,500" || !got.Offerings[1].OutOfStock {
		t.Errorf("offerings = %+v", got.Offerings)
	}
	if len(got.ShopItems) != 2 || got.ShopItems[0].Name != "Forever Bright Toothgel" || !strings.Contains(got.ShopItems[0].Link, "distribID=254200099998") {
		t.Errorf("shop items = %+v", got.ShopItems)
	}
	if got.Sales == nil || len(got.Sales.Couriers) == 0 || !strings.Contains(got.VideoURL, "YRvN_JkHSzQ") || got.PrivacyURL != "https://own.example/privacy" {
		t.Errorf("sales %+v video %q privacy %q", got.Sales, got.VideoURL, got.PrivacyURL)
	}
}

// Another business tells its own delivery areas, read from logistics as they are now. Only areas
// it delivers to are told, and a logistics fault leaves them out without holding up the answer.
func TestDeliveryAreasComeFromLogistics(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/") || !strings.HasSuffix(r.URL.Path, "/zones/coverage") {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"currency":"KES","policy":"zones","min_fee":100,"zones":[
			{"name":"CBD","zone_type":"delivery","fee":150,"free":false,"aliases":["town"],"center":{"lat":1,"lng":2}},
			{"name":"Mall","zone_type":"delivery","fee":0,"free":true},
			{"name":"Airport","zone_type":"exclusion","fee":0},
			{"name":"Shop","zone_type":"pickup","fee":0}]}`))
	}))
	defer srv.Close()
	read := NewAreaReader(srv.URL + "/")
	got, err := read(context.Background(), "a shop")
	want := []FactArea{{Name: "CBD", Fee: "KES 150", Aliases: []string{"town"}}, {Name: "Mall", Fee: "free"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("areas = %+v, %v", got, err)
	}
	if status = http.StatusNotFound; true {
		if got, err := read(context.Background(), "nobody"); err != nil || got != nil {
			t.Errorf("a business without delivery: %+v %v", got, err)
		}
	}
	status = http.StatusBadGateway
	if _, err := read(context.Background(), "a-shop"); err == nil {
		t.Error("a fault must be reported")
	}
	if NewAreaReader(" ") != nil {
		t.Error("no address, no reader")
	}

	db := openDB(t)
	tid := seedTenant(t, db)
	facts, err := NewService(db, nil, zap.NewNop()).WithDeliveryAreas(read).BusinessFacts(context.Background(), tid)
	if err != nil || len(facts.DeliveryAreas) != 0 || facts.Sales == nil || len(facts.Sales.Steps) == 0 || len(facts.ShopItems) != 0 {
		t.Errorf("facts = %+v, %v", facts, err)
	}
}

// The settings page shows what holds and what is inherited, saves only the difference, and names
// what is wrong with a value.
func TestSettingsSalesPlay(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	h := NewHandler(NewService(db, nil, zap.NewNop()), zap.NewNop())
	call := func(method, body string) (int, Settings) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/tenant/os-settings", strings.NewReader(body))
		req.Header.Set("X-Tenant-ID", tid.String())
		rec := httptest.NewRecorder()
		if method == http.MethodPut {
			h.PutSettings(rec, req)
		} else {
			h.GetSettings(rec, req)
		}
		var s Settings
		_ = json.Unmarshal(rec.Body.Bytes(), &s)
		return rec.Code, s
	}
	if code, s := call(http.MethodGet, ""); code != http.StatusOK || s.SalesPlay == nil || s.SalesPlayInherited == nil || *s.SalesPlay.Delivery != "" {
		t.Fatalf("GET %d %+v", code, s.SalesPlay)
	}
	if code, _ := call(http.MethodPut, `{"sales_play":{"delivery":"We deliver in Eldoret every day.","proof":[{"text":"Mary opened her second shop with us.","url":""}]}}`); code != http.StatusOK {
		t.Fatalf("PUT %d", code)
	}
	if p := salesplay.Load(ctx, db, tid, "generic"); p.Delivery != "We deliver in Eldoret every day." || len(p.Proof) != 1 {
		t.Fatalf("stored = %+v", p)
	}
	// A save of something else keeps it.
	if code, s := call(http.MethodPut, `{"competitors":["Rival"]}`); code != http.StatusOK || *s.SalesPlay.Delivery == "" {
		t.Fatalf("another save wiped the play: %d %+v", code, s.SalesPlay)
	}
	if code, _ := call(http.MethodPut, `{"sales_play":{"proof":[{"text":"x","url":"http://plain.example"}]}}`); code != http.StatusBadRequest {
		t.Fatalf("an unsafe link was saved: %d", code)
	}
}
