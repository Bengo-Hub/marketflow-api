package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// fakePlan is a tenant's plan as subscriptions-api would answer it.
type fakePlan struct {
	features map[string]bool
	limits   map[string]int
	unknown  bool // the snapshot could not be read
}

func gateFor(plans map[string]fakePlan, counts map[string]int, countErr error) *PlanGate {
	return &PlanGate{
		HasFeature: func(_ context.Context, tenantID, feature string) bool {
			p, ok := plans[tenantID]
			if !ok || p.unknown {
				return true // ConsumerHasFeature fails open
			}
			return p.features[feature]
		},
		Limit: func(_ context.Context, tenantID, key string) (int, bool, bool) {
			p, ok := plans[tenantID]
			if !ok || p.unknown {
				return 0, false, false
			}
			n, has := p.limits[key]
			return n, has, true
		},
		Count: map[string]PlanCounter{
			"max_funnels": func(_ context.Context, tenantID uuid.UUID) (int, error) {
				return counts[tenantID.String()], countErr
			},
		},
		Logger: zap.NewNop(),
	}
}

func serve(mw func(http.Handler) http.Handler, claims *authclient.Claims, hdrTenant string) *httptest.ResponseRecorder {
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/funnels", nil)
	req.Header.Set("X-Tenant-ID", hdrTenant)
	if claims != nil {
		req = req.WithContext(authclient.ContextWithClaims(req.Context(), claims))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPlanRoomFollowsThePlanLimit(t *testing.T) {
	starter, pro, owner := uuid.NewString(), uuid.NewString(), uuid.NewString()
	plans := map[string]fakePlan{
		starter: {limits: map[string]int{"max_funnels": 1}},
		pro:     {limits: map[string]int{"max_funnels": -1}},
		// The platform owner's snapshot is exempt: every feature and no limits at all.
		owner: {limits: map[string]int{}},
	}
	counts := map[string]int{starter: 1, pro: 500, owner: 900}
	g := gateFor(plans, counts, nil)

	rec := serve(g.Room("max_funnels"), &authclient.Claims{TenantID: starter}, starter)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("starter at its limit of 1: want 402, got %d", rec.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "usage_limit_exceeded" || body["metric"] != "max_funnels" || body["limit"] != float64(1) || body["used"] != float64(1) {
		t.Fatalf("402 body: %v", body)
	}
	if rec := serve(g.Room("max_funnels"), &authclient.Claims{TenantID: pro}, pro); rec.Code != http.StatusCreated {
		t.Fatalf("-1 is unlimited: got %d", rec.Code)
	}
	if rec := serve(g.Room("max_funnels"), &authclient.Claims{TenantID: owner}, owner); rec.Code != http.StatusCreated {
		t.Fatalf("the platform owner has no limits: got %d", rec.Code)
	}
	counts[starter] = 0
	if rec := serve(g.Room("max_funnels"), &authclient.Claims{TenantID: starter}, starter); rec.Code != http.StatusCreated {
		t.Fatalf("starter with room: got %d", rec.Code)
	}
}

func TestPlanRoomChecksTheTenantActedFor(t *testing.T) {
	full, empty := uuid.NewString(), uuid.NewString()
	plans := map[string]fakePlan{
		full:  {limits: map[string]int{"max_funnels": 1}},
		empty: {limits: map[string]int{"max_funnels": 1}},
	}
	g := gateFor(plans, map[string]int{full: 1, empty: 0}, nil)
	// A signed-in user is held to their own tenant, whatever the header says.
	if rec := serve(g.Room("max_funnels"), &authclient.Claims{TenantID: full}, empty); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("the token's tenant is checked: %d", rec.Code)
	}
	// A service key (the AI agent's create_funnel tool) acts for the header's tenant.
	if rec := serve(g.Room("max_funnels"), &authclient.Claims{IsService: true}, full); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("a service call is checked against the tenant it acts for: %d", rec.Code)
	}
	if rec := serve(g.Room("max_funnels"), &authclient.Claims{IsService: true}, empty); rec.Code != http.StatusCreated {
		t.Fatalf("service call with room: %d", rec.Code)
	}
}

func TestPlanRoomFailsOpen(t *testing.T) {
	down, broken := uuid.NewString(), uuid.NewString()
	plans := map[string]fakePlan{
		down:   {unknown: true},
		broken: {limits: map[string]int{"max_funnels": 1}},
	}
	if rec := serve(gateFor(plans, nil, nil).Room("max_funnels"), &authclient.Claims{TenantID: down}, down); rec.Code != http.StatusCreated {
		t.Fatalf("an unreadable plan does not block: %d", rec.Code)
	}
	if rec := serve(gateFor(plans, nil, errors.New("db down")).Room("max_funnels"), &authclient.Claims{TenantID: broken}, broken); rec.Code != http.StatusCreated {
		t.Fatalf("a failed count does not block: %d", rec.Code)
	}
	if rec := serve(gateFor(plans, nil, nil).Room("max_unknown_key"), &authclient.Claims{TenantID: broken}, broken); rec.Code != http.StatusCreated {
		t.Fatalf("a key without a counter does not block: %d", rec.Code)
	}
	var nilGate *PlanGate
	if rec := serve(nilGate.Room("max_funnels"), nil, broken); rec.Code != http.StatusCreated {
		t.Fatalf("an unwired gate passes: %d", rec.Code)
	}
}

func TestPlanFeatureFollowsThePlan(t *testing.T) {
	starter, growth := uuid.NewString(), uuid.NewString()
	plans := map[string]fakePlan{
		starter: {features: map[string]bool{"shortlinks": true}},
		growth:  {features: map[string]bool{"funnel_builder": true, "unlimited_campaigns": true}},
	}
	g := gateFor(plans, nil, nil)
	rec := serve(g.Feature("funnel_builder"), &authclient.Claims{TenantID: starter}, starter)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("starter has no funnel_builder: want 403, got %d", rec.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "feature_not_available" || body["required_feature"] != "funnel_builder" {
		t.Fatalf("the fleet's feature_locked body: %v", body)
	}
	if rec := serve(g.Feature("funnel_builder"), &authclient.Claims{TenantID: growth}, growth); rec.Code != http.StatusCreated {
		t.Fatalf("growth has funnel_builder: %d", rec.Code)
	}
	if rec := serve(g.Feature("basic_campaigns", "unlimited_campaigns"), &authclient.Claims{IsService: true}, growth); rec.Code != http.StatusCreated {
		t.Fatalf("any one of the codes is enough: %d", rec.Code)
	}
	if rec := serve(g.Feature("basic_campaigns", "unlimited_campaigns"), &authclient.Claims{IsService: true}, starter); rec.Code != http.StatusForbidden {
		t.Fatalf("a service call is held to the tenant's plan: %d", rec.Code)
	}
}

// max_integrations (owner, 2026-12-02): a new connection at the limit is refused; reconnecting an
// integration the tenant already has takes no new slot and passes.
func TestPlanRoomUnlessAlreadyConnected(t *testing.T) {
	tid := uuid.NewString()
	g := gateFor(map[string]fakePlan{tid: {limits: map[string]int{"max_funnels": 1}}}, map[string]int{tid: 1}, nil)
	connected := func(have bool) func(context.Context, uuid.UUID) bool {
		return func(context.Context, uuid.UUID) bool { return have }
	}
	if rec := serve(g.RoomUnless("max_funnels", connected(false)), &authclient.Claims{TenantID: tid}, tid); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("a new connection at the limit: want 402, got %d", rec.Code)
	}
	if rec := serve(g.RoomUnless("max_funnels", connected(true)), &authclient.Claims{TenantID: tid}, tid); rec.Code != http.StatusCreated {
		t.Fatalf("a reconnect passes: got %d", rec.Code)
	}
}
