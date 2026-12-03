package creative

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// Tactics and the teaser series follow the plan; an exempt person, an exempt tenant and a code
// an older catalogue does not know yet pass; a service key's own flags are not the tenant's.
func TestCheckStudioFeature(t *testing.T) {
	tid, owner := uuid.New(), uuid.New()
	plan := map[string]bool{FeatureAdRemix: true}
	listed := map[string]bool{FeatureAdRemix: true, FeatureAdTactics: true}
	inCatalog := func(_ context.Context, code string) (bool, bool) { return listed[code], true }
	s := NewService(nil, zap.NewNop()).
		WithFeatureCheck(NewFeatureGate(func(_ context.Context, _, f string) bool { return plan[f] }, inCatalog)).
		WithStudioGate(&StudioGate{
			Exempt: func(_ context.Context, id uuid.UUID) bool { return id == owner },
		})
	ctx := context.Background()
	if err := s.CheckStudioFeature(ctx, tid, FeatureAdRemix); err != nil {
		t.Fatalf("included tool refused: %v", err)
	}
	err := s.CheckStudioFeature(ctx, tid, FeatureAdTactics)
	var nip *NotInPlanError
	if !errors.As(err, &nip) || nip.Feature != FeatureAdTactics || !strings.Contains(err.Error(), "ad tactics") {
		t.Fatalf("tactics without the plan: %v", err)
	}
	// The catalogue does not know the series code yet: allowed.
	if err := s.CheckStudioFeature(ctx, tid, FeatureTeaserSeries); err != nil {
		t.Fatalf("unknown code locked: %v", err)
	}
	if err := s.CheckStudioFeature(ctx, owner, FeatureAdTactics); err != nil {
		t.Fatalf("platform tenant refused: %v", err)
	}
	demo := authclient.ContextWithClaims(ctx, &authclient.Claims{TenantID: tid.String(), IsDemo: true})
	if err := s.CheckStudioFeature(demo, tid, FeatureAdTactics); err != nil {
		t.Fatalf("exempt person refused: %v", err)
	}
	svc := authclient.ContextWithClaims(ctx, &authclient.Claims{IsService: true, IsPlatformOwner: true, TenantID: tid.String()})
	if err := s.CheckStudioFeature(svc, tid, FeatureAdTactics); !errors.Is(err, ErrNotInPlan) {
		t.Fatalf("service key passed the plan: %v", err)
	}
	// No gate wired: off.
	if err := NewService(nil, zap.NewNop()).CheckStudioFeature(ctx, tid, FeatureAdTactics); err != nil {
		t.Fatalf("gate off refused: %v", err)
	}
}

// The remix month starts at the billing period, stepped forward to this month for a yearly
// period, else the first of the calendar month.
func TestRemixPeriodStart(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	tid := uuid.New()
	s := NewService(nil, zap.NewNop())
	s.nowFn = func() time.Time { return now }
	if got := s.remixPeriodStart(context.Background(), tid); !got.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("calendar month start = %v", got)
	}
	s.WithStudioGate(&StudioGate{PeriodStart: func(context.Context, string) (time.Time, bool) {
		return time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC), true
	}})
	if got := s.remixPeriodStart(context.Background(), tid); !got.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("yearly period stepped = %v", got)
	}
}

// Through the handler: a remix past ad_remix_monthly is a 402 usage_limit_exceeded, tactics
// without the plan a 403, and a plan without the limit key is unlimited.
func TestStudioGateHandlers(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := tenantRow(t, db, map[string]any{})
	list := []any{}
	for i := 0; i < 3; i++ {
		list = append(list, map[string]any{"id": uuid.NewString(), "key": brandimages.Prefix(tid) + "2026/12/" + uuid.NewString() + ".jpg"})
	}
	if _, err := db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{brandimages.MetadataKey: list}).Save(ctx); err != nil {
		t.Fatal(err)
	}
	plan := map[string]bool{FeatureVideoTemplate: true, FeatureAdRemix: true}
	limit, hasLimit := 1, true
	s := NewService(db, zap.NewNop()).WithFeatureCheck(func(_ context.Context, _, f string) bool { return plan[f] }).
		WithStudioGate(&StudioGate{Limit: func(context.Context, string, string) (int, bool, bool) { return limit, hasLimit, true }})
	b := newBrief(t, s, tid)
	h := NewHandler(s, nil, nil, zap.NewNop())
	r := chi.NewRouter()
	r.Post("/creative/briefs/{id}/video-ads", h.CreateVideoAd)
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/creative/briefs/"+b.ID.String()+"/video-ads", strings.NewReader(body))
		req.Header.Set("X-Tenant-ID", tid.String())
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	remix := `{"remix":{"hook_type":"a question","pacing":"fast cuts"}}`
	if rec := call(remix); rec.Code != http.StatusAccepted {
		t.Fatalf("first remix: %d %s", rec.Code, rec.Body)
	}
	rec := call(remix)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("second remix past the limit: %d %s", rec.Code, rec.Body)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "usage_limit_exceeded" || body["metric"] != LimitAdRemixMonthly || body["used"] != float64(1) {
		t.Fatalf("wrong limit body: %s", rec.Body)
	}
	// An ad without a remix is not counted or refused.
	if rec := call(`{}`); rec.Code != http.StatusAccepted {
		t.Fatalf("plain ad: %d %s", rec.Code, rec.Body)
	}
	// Tactics need the plan feature.
	if rec := call(`{"tactics":["problem_solution"]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("tactics without the plan: %d %s", rec.Code, rec.Body)
	}
	// A plan without the key is unlimited.
	hasLimit = false
	if rec := call(remix); rec.Code != http.StatusAccepted {
		t.Fatalf("remix without a limit key: %d %s", rec.Code, rec.Body)
	}
}
