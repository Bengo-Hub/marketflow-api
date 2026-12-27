package adsmanager

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
)

func TestRunArea(t *testing.T) {
	for _, c := range []struct{ choice, city, want string }{
		{"", "Kisumu", AreaNear}, {AreaNear, "Kisumu", AreaNear}, {AreaCountry, "Kisumu", AreaCountry},
		{"", "", AreaCountry}, {AreaNear, "", AreaCountry},
	} {
		if got := runArea(c.choice, c.city); got != c.want {
			t.Errorf("runArea(%q, %q) = %q, want %q", c.choice, c.city, got, c.want)
		}
	}
	if (&Handler{}).homeCity(context.Background(), uuid.New()) != "" {
		t.Error("no city source means no city")
	}
}

// Google gets the county by name; a place it does not know, or a lookup that fails, leaves the
// whole country and says so in the plan.
func TestGoogleArea(t *testing.T) {
	status, answer, calls := http.StatusOK, "", 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	h := &Handler{Logger: zap.NewNop()}
	run := func(area string) (*googleTarget, PlatformPlan) {
		gt := &googleTarget{ads: google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "t"}}
		pp := PlatformPlan{Platform: runads.Google}
		h.googleArea(context.Background(), &planCtx{tenant: &ent.Tenant{}, area: area, city: "Kisumu"}, gt, &pp)
		return gt, pp
	}

	answer = `{"geoTargetConstantSuggestions":[{"reach":"560000","geoTargetConstant":{"id":"9070290","name":"Kisumu County","countryCode":"KE","targetType":"County","status":"ENABLED"}}]}`
	if gt, pp := run(AreaNear); gt.place.ID != 9070290 || pp.Area != "Kisumu County" || len(pp.Notes) != 0 {
		t.Fatalf("near: %+v %+v", gt.place, pp)
	}
	calls = 0
	if gt, pp := run(AreaCountry); gt.place.ID != 0 || pp.Area != wholeCountry || calls != 0 {
		t.Fatalf("the whole country asks nothing: %+v %+v calls %d", gt.place, pp, calls)
	}
	answer = `{}`
	if gt, pp := run(AreaNear); gt.place.ID != 0 || pp.Area != wholeCountry || len(pp.Notes) != 1 {
		t.Fatalf("unknown place: %+v %+v", gt.place, pp)
	}
	status, answer = http.StatusBadRequest, `{"error":{"message":"no"}}`
	if gt, pp := run(AreaNear); gt.place.ID != 0 || pp.Area != wholeCountry || len(pp.Notes) != 1 {
		t.Fatalf("failed lookup: %+v %+v", gt.place, pp)
	}
}

// The owner sees the area in the message, and another area is another plan to confirm.
func TestAreaInPlan(t *testing.T) {
	plan := func(area string) *RunPlan {
		return &RunPlan{Days: 7, Currency: "KES", Total: 7000, Platforms: []PlatformPlan{{Platform: runads.Meta, Enabled: true, Daily: 1000, Area: area}}}
	}
	near, all := plan("Kisumu and 45 km around it"), plan(wholeCountry)
	if !strings.Contains(PlanText(near), "Shown in Kisumu and 45 km around it") || !strings.Contains(PlanSummary(near), "shown in Kisumu and 45 km around it") {
		t.Fatalf("the messages show the area:\n%s\n%s", PlanText(near), PlanSummary(near))
	}
	if planFingerprint(near, 0) == planFingerprint(all, 0) {
		t.Fatal("a changed area must be confirmed again")
	}
}

// A guided TikTok plan names the city to choose, and the plan carries the choice for the page.
func TestRunAdsPlanCarriesArea(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, map[string]any{"platforms": []any{"tiktok"}, "daily_budget": map[string]any{"tiktok": float64(4000)}})
	withAdvertiser(t, db, tid, "KES")
	h := runAdsHandler(db)
	h.BusinessCity = func(context.Context, uuid.UUID) string { return "Kisumu" }
	steps := func(ch Choice) (*RunPlan, string) {
		plan, _, err := h.BuildPlan(context.Background(), tid, vid, ch)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, s := range plan.Platforms[2].Steps {
			b.WriteString(s.Label + "\n")
		}
		return plan, b.String()
	}
	if plan, s := steps(Choice{}); plan.Area != AreaNear || plan.AreaCity != "Kisumu" || !strings.Contains(s, "the location Kisumu") {
		t.Fatalf("near is the default: %q %q\n%s", plan.Area, plan.AreaCity, s)
	}
	if plan, s := steps(Choice{Area: AreaCountry}); plan.Area != AreaCountry || plan.AreaCity != "Kisumu" || strings.Contains(s, "Kisumu") {
		t.Fatalf("the owner's choice wins: %q %q\n%s", plan.Area, plan.AreaCity, s)
	}
}
