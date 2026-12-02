package subscriptions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// Owner, 2026-12-02: the demo tenant gets the Free plan. Its snapshot (exempt, every feature, no
// limits, is_demo_bypass) is replaced by the free plan's features and limits wherever the cached
// snapshot is read; the platform owner's exempt snapshot (no demo mark) keeps everything.
func TestDemoFollowsTheFreePlan(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tenants/demo-t/subscription":
			_, _ = w.Write([]byte(`{"features":["basic_campaigns","paid_ads_launch","funnel_builder"],"limits":{},"exempt":true,"is_demo_bypass":true}`))
		case "/api/v1/tenants/owner-t/subscription":
			_, _ = w.Write([]byte(`{"features":["basic_campaigns","paid_ads_launch","funnel_builder"],"limits":{},"exempt":true}`))
		case "/api/v1/tenants/errpath-t/subscription":
			// subscriptions-api's older error-path answer: the mark without exempt, sent for the
			// platform owner too, so it is never read as the demo.
			_, _ = w.Write([]byte(`{"features":[],"limits":{},"is_demo_bypass":true}`))
		case "/api/v1/plans/code/FREE_T":
			_, _ = w.Write([]byte(`{"plan":{"planCode":"FREE_T","tierLimits":{"max_campaigns":1,"max_leads":50},"features":[{"featureCode":"basic_campaigns","isIncluded":true},{"featureCode":"funnel_builder","isIncluded":false}]}}`))
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	SetDemoPlan("FREE_T")
	defer SetDemoPlan("")
	c := NewClient(Config{ServiceURL: srv.URL})
	ctx := context.Background()

	if !c.ConsumerHasFeature(ctx, "demo-t", "basic_campaigns") || c.ConsumerHasFeature(ctx, "demo-t", "funnel_builder") {
		t.Fatal("the demo has the free plan's features only")
	}
	if c.StrictHasFeature(ctx, "demo-t", "paid_ads_launch") {
		t.Fatal("the demo gets no paid_ads_launch waiver")
	}
	if n, has, known := c.StrictLimit(ctx, "demo-t", "max_campaigns"); n != 1 || !has || !known {
		t.Fatalf("the demo has the free plan's limits: %d %v %v", n, has, known)
	}
	e, _ := c.Snapshot(ctx, "demo-t", false)
	if e.Bypass() || e.DemoPlan != "FREE_T" {
		t.Fatalf("demo snapshot: bypass %v plan %q", e.Bypass(), e.DemoPlan)
	}
	if !c.ConsumerHasFeature(ctx, "owner-t", "funnel_builder") || !slices.Contains(c.cachedEntitlements(ctx, "owner-t").Features, "paid_ads_launch") {
		t.Fatal("the platform owner keeps every feature")
	}
	if _, has, _ := c.StrictLimit(ctx, "owner-t", "max_campaigns"); has {
		t.Fatal("the platform owner has no limits")
	}
	if !c.ConsumerHasFeature(ctx, "errpath-t", "funnel_builder") {
		t.Fatal("the error-path answer still bypasses")
	}
}
