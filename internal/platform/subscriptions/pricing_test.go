package subscriptions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicPlansAndCreditCatalog(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/v1/plans":
			_, _ = w.Write([]byte(`{"data":[{"planCode":"MF_GROWTH","name":"MarketFlow Growth","billingCycle":"MONTHLY","basePrice":4500,"currency":"KES","isPublic":true,"serviceTag":"marketflow"},{"planCode":"HIDDEN","name":"Hidden","basePrice":1,"isPublic":false}]}`))
		case "/api/v1/credits/catalog":
			_, _ = w.Write([]byte(`{"services":[{"service":"ai_credits","label":"AI credits","bundles":[{"code":"bundle_60","units":60,"price_kes":750}],"tiers":[{"code":"ai_pro","name":"AI Pro","price_kes":3000,"monthly_units":400}]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pricingMu.Lock()
	plansCache, creditsCache = nil, nil
	pricingMu.Unlock()

	c := NewClient(Config{ServiceURL: srv.URL, RequestTimeout: time.Second})
	ctx := context.Background()
	plans, err := c.PublicPlans(ctx)
	if err != nil || len(plans) != 1 || plans[0].PlanCode != "MF_GROWTH" || plans[0].BasePrice != 4500 || *plans[0].ServiceTag != "marketflow" {
		t.Fatalf("plans %+v err %v", plans, err)
	}
	if _, err := c.PublicPlans(ctx); err != nil || calls.Load() != 1 {
		t.Fatalf("plans are cached: %d calls, err %v", calls.Load(), err)
	}
	cat, err := c.CreditCatalog(ctx)
	// The catalog in this test states no currency, so the default applies.
	if err != nil || len(cat) != 1 || cat[0].Bundles[0].PriceKES != 750 || cat[0].Tiers[0].Name != "AI Pro" || cat[0].Currency != DefaultCreditCurrency {
		t.Fatalf("catalog %+v err %v", cat, err)
	}
	if _, err := NewClient(Config{}).PublicPlans(ctx); err == nil {
		t.Fatal("an unconfigured client must fail")
	}
}
