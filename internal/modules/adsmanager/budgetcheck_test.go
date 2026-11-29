package adsmanager

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/platform/runads"
)

func usdAt130(_ context.Context, c string) (float64, error) {
	if c == "USD" {
		return 130, nil
	}
	return 0, errNoRate
}

// A TikTok daily budget under TikTok's ad group minimum stops the plan with the amount it needs,
// the plan carries the recommendation, and confirming it is refused with a 400.
func TestRunAdsBudgetUnderPlatformMinimum(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, map[string]any{"platforms": []any{"tiktok"}, "days": float64(7), "currency": "USD",
		"amounts_currency": "USD", "daily_budget": map[string]any{"tiktok": float64(10)}})
	withAdvertiser(t, db, tid, "USD")
	h := runAdsHandler(db)
	h.KESPer = usdAt130
	ctx := context.Background()
	plan, _, err := h.BuildPlan(ctx, tid, vid, Choice{})
	if err != nil {
		t.Fatal(err)
	}
	tk := plan.Platforms[2]
	if plan.Ready || plan.Budget == nil || plan.Budget.Fits || !strings.Contains(strings.Join(tk.Blockers, " "), "TikTok needs at least USD 20 a day") {
		t.Fatalf("under the minimum: ready %v budget %+v blockers %v", plan.Ready, plan.Budget, tk.Blockers)
	}
	if plan.Budget.Platform[0].RecommendedDaily != 20 || plan.Budget.RecommendedCap != 140 {
		t.Fatalf("recommendation: %+v", plan.Budget)
	}
	w := postJSON(h.Run, tid, RunInput{VersionID: vid.String(), Fingerprint: plan.Fingerprint}, "")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "budget_does_not_fit") {
		t.Fatalf("confirm = %d %s", w.Code, w.Body)
	}

	// At the minimum, but a cap of USD 100 cannot hold 7 days: the blocker names the cap needed.
	capTen := int64(100)
	ch := Choice{Currency: "USD", TotalCap: &capTen, Platforms: []PlatformChoice{{Platform: "tiktok", Daily: 20}}}
	plan, _, _ = h.BuildPlan(ctx, tid, vid, ch)
	if plan.Ready || !strings.Contains(strings.Join(plan.Blockers, " "), "raise the cap to USD 140") || plan.Budget.MaxDaysAtCap != 5 {
		t.Fatalf("cap: %v %+v", plan.Blockers, plan.Budget)
	}
	ch.Days = 5
	plan, _, _ = h.BuildPlan(ctx, tid, vid, ch)
	if !plan.Ready || !plan.Budget.Fits {
		t.Fatalf("5 days at 20 fit a cap of 100: %v %v %+v", plan.Blockers, plan.Platforms[2].Blockers, plan.Budget)
	}
	ids := map[string]bool{}
	for _, o := range plan.Platforms[2].Checklist {
		ids[o.ID] = true
	}
	if !ids["tiktok_adgroup_budget"] || !ids["tiktok_learning"] {
		t.Fatalf("checklist: %+v", plan.Platforms[2].Checklist)
	}
}

// The budget check endpoint answers for the platforms asked, in the currency asked.
func TestBudgetCheckEndpoint(t *testing.T) {
	db := runAdsDB(t)
	tid, _ := runAdsFixture(t, db, nil)
	h := runAdsHandler(db)
	h.KESPer = usdAt130
	w := postJSON(h.BudgetCheck, tid, map[string]any{"platforms": []string{"google", "meta"}, "days": 7, "daily_budget": 5, "total_cap": 10, "currency": "USD"}, "")
	if w.Code != http.StatusOK {
		t.Fatalf("check = %d %s", w.Code, w.Body)
	}
	var res struct {
		Fits           bool    `json:"fits"`
		MinCap         float64 `json:"min_cap"`
		RecommendedCap float64 `json:"recommended_cap"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	// Google 10 and Meta 3 a day (KES 300 floor at 130): 7 days need at least 91; raising Google to 10 makes 105.
	if res.Fits || res.MinCap != 91 || res.RecommendedCap != 105 {
		t.Fatalf("result: %s", w.Body)
	}
	if w := postJSON(h.BudgetCheck, tid, map[string]any{"platforms": []string{"google"}, "days": 400}, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("400 days: %d", w.Code)
	}
}

// The learning phase item sizes 50 results in 7 days from the past cost per result, and is
// included once the daily budget reaches it; the cap it would need is the whole plan's.
func TestLearningItem(t *testing.T) {
	in := checkIn{pp: PlatformPlan{Platform: runads.Meta, Daily: 10, Days: 7}, cur: "USD",
		past: &runads.Past{Spend: 140, Leads: 70}, cap: 100, otherTotal: 30}
	o := learningItem(in, runads.Meta, "src")
	// 2 a result: 50 results in 7 days is about 14.29, so 15 a day, 105 over the run.
	if o.Status != OptNeedsBudget || o.RecommendedDaily != 15 || o.RecommendedTotal != 105 || o.Included || o.CapNeeded != 135 {
		t.Fatalf("item = %+v", o)
	}
	in.pp.Daily = 15
	if o = learningItem(in, runads.Meta, "src"); o.Status != OptApplied || !o.Included {
		t.Fatalf("covered = %+v", o)
	}
	in.past = nil
	if o = learningItem(in, runads.Meta, "src"); o.Status != OptInfo || o.RecommendedDaily != 0 {
		t.Fatalf("no data = %+v", o)
	}
	g := googleChecklist(checkIn{pp: PlatformPlan{Platform: runads.Google, Daily: 5, Days: 7}, cur: "USD", googleRec: 9, headlines: 4, longHeads: 1, descs: 2, pictures: 1, country: "KE"})
	got := map[string]Optimisation{}
	for _, x := range g {
		got[x.ID] = x
	}
	if got["google_acquisition"].Status != OptApplied || got["google_ad_strength"].Status != OptAction ||
		got["google_recommended_budget"].RecommendedDaily != 9 || got["google_conversions"].Status != OptAction || got["google_learning"].Status != OptInfo {
		t.Fatalf("google checklist = %+v", g)
	}
}
