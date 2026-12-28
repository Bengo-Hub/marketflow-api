package adsmanager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
)

// The radius around a place is 45 km unless the owner chose one, always 25 to 65 km (owner,
// 2026-12-28).
func TestLocalRadiusLimits(t *testing.T) {
	h := &Handler{}
	for chosen, want := range map[int]int{0: 45, -3: 45, 10: 25, 25: 25, 30: 30, 45: 45, 65: 65, 80: 65} {
		if got := h.localRadius(context.Background(), chosen); got != want {
			t.Errorf("radius for %d = %d, want %d", chosen, got, want)
		}
	}
}

// A sign-up boost starts with the budget Meta learns from; the business's own saved budget and the
// other goals keep theirs.
func TestLearningBudget(t *testing.T) {
	d := WABoostDefaults{BudgetKES: 3000, Days: 7, Objective: "leads"}
	if got := learningBudget(d, nil, 650); got.BudgetKES != 4550 {
		t.Fatalf("leads: %+v", got)
	}
	if got := learningBudget(d, map[string]any{WhatsAppBoostKey: map[string]any{"budget_kes": float64(3000)}}, 650); got.BudgetKES != 3000 {
		t.Fatalf("the business's own budget: %+v", got)
	}
	d.Objective = "traffic"
	if got := learningBudget(d, nil, 650); got.BudgetKES != 3000 {
		t.Fatalf("another goal: %+v", got)
	}
}

// boostFormHandler is a tenant with a Meta ad account and a Page, a fake Graph API that knows
// Nairobi and two interests, and a fake writer.
func boostFormHandler(t *testing.T, db *ent.Client, tid uuid.UUID, town string) (*Handler, string) {
	t.Helper()
	ctx := context.Background()
	key, _ := encryption.GenerateKey()
	keys := encryption.NewKeyProvider(nil, key)
	tok, err := keys.Encrypt(ctx, "user-token")
	if err != nil {
		t.Fatal(err)
	}
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").SetExternalID("act_9").
		SetDisplayName("Ads").SetStatus("active").SetTokenCiphertext(tok).SetMetadata(map[string]any{"currency": "KES"}).SaveX(ctx)
	db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("facebook_page").SetExternalID("77").
		SetDisplayName("Page").SetStatus("active").ExecX(ctx)
	t.Cleanup(func() { _, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantIDEQ(tid)).Exec(ctx) })

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "/search") && q.Get("type") == "adgeolocation" && strings.EqualFold(q.Get("q"), "Nairobi"):
			_, _ = w.Write([]byte(`{"data":[{"key":"1218056","name":"Nairobi","type":"city","region":"Nairobi Area","country_code":"KE"}]}`))
		case strings.HasSuffix(r.URL.Path, "/search") && q.Get("type") == "adinterest" && q.Get("q") == "Skin care":
			_, _ = w.Write([]byte(`{"data":[{"id":"2","name":"Skin care (cosmetics)"}]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(graph.Close)
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []string{"Skin care"}})
	}))
	t.Cleanup(ai.Close)

	client := meta.NewClient("v27.0").WithBaseURL(graph.URL)
	return &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Meta: client,
		BusinessCity: func(context.Context, uuid.UUID) string { return town },
		PrivacyURL:   func(*ent.Tenant) string { return "https://shop.example/privacy" },
		AdText:       func(context.Context, *ent.CreativeVersion) string { return "Soft skin in a week, made in Nairobi." },
		Interests: &adinterests.Finder{DB: db, Meta: client, Logger: zap.NewNop(),
			Writer: &fieldsuggest.Client{URL: ai.URL, Key: "k", HTTP: ai.Client(), Sleep: func(context.Context, time.Duration) {}}},
	}, acc.ID.String()
}

func getForm(t *testing.T, h http.HandlerFunc, tid uuid.UUID, query string, out any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/?"+query, nil)
	r.Header.Set("X-Tenant-ID", tid.String())
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}

// The Boost form opens with the business's town as Meta knows it, 45 km around it, the written ad
// text and the learning budget.
func TestBoostPresetStartsNearTheBusiness(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	h, acc := boostFormHandler(t, db, tid, "Nairobi")
	var p BoostPreset
	getForm(t, h.BoostPresetFor, tid, "version_id="+vid.String(), &p)
	if len(p.Cities) != 1 || p.Cities[0].Key != "1218056" || p.Cities[0].RadiusKm != 45 || p.Place != "Nairobi" {
		t.Fatalf("place %q cities %+v", p.Place, p.Cities)
	}
	if p.RadiusKm != 45 || p.RadiusMinKm != 25 || p.RadiusMaxKm != 65 {
		t.Fatalf("radius %d, %d to %d", p.RadiusKm, p.RadiusMinKm, p.RadiusMaxKm)
	}
	if p.Message != "Soft skin in a week, made in Nairobi." || p.Objective != "leads" || p.AdAccountConnID != acc || p.Budgets[acc] != 650*int64(p.Days) {
		t.Fatalf("form %+v", p)
	}
}

// A town Meta does not know is still handed over, so the form can search for it; without a town
// the form opens on the whole country.
func TestBoostPresetTownMetaDoesNotKnow(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	h, _ := boostFormHandler(t, db, tid, "Kaptembwo")
	var p BoostPreset
	getForm(t, h.BoostPresetFor, tid, "version_id="+vid.String(), &p)
	if p.Place != "Kaptembwo" || p.Cities == nil || len(p.Cities) != 0 {
		t.Fatalf("place %q cities %+v", p.Place, p.Cities)
	}
	h.BusinessCity = nil
	p = BoostPreset{}
	getForm(t, h.BoostPresetFor, tid, "version_id="+vid.String(), &p)
	if p.Place != "" || len(p.Cities) != 0 {
		t.Fatalf("no town known: %q %+v", p.Place, p.Cities)
	}
}

// The form shows the interests the audience starts from, and says when they do not apply.
func TestBoostAudience(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	h, acc := boostFormHandler(t, db, tid, "Nairobi")
	query := "version_id=" + vid.String() + "&ad_account_id=" + acc
	var got BoostAudience
	getForm(t, h.BoostAudienceFor, tid, query, &got)
	if !got.Applies || len(got.Interests) != 1 || got.Interests[0].ID != "2" {
		t.Fatalf("audience %+v", got)
	}
	h.Interests = nil
	got = BoostAudience{}
	getForm(t, h.BoostAudienceFor, tid, query, &got)
	if got.Applies || got.Interests != nil {
		t.Fatalf("no finder: %+v", got)
	}
}

// The launch keeps the owner's choice of interests: a list as chosen, an empty one as none.
func TestStoredPlanTellsNoChoiceFromNone(t *testing.T) {
	for _, c := range []struct {
		body string
		none bool
		n    int
	}{{`{}`, true, 0}, {`{"interests":null}`, true, 0}, {`{"interests":[]}`, false, 0}, {`{"interests":[{"id":"2","name":"Skin care"}]}`, false, 1}} {
		var in BoostInput
		if err := json.Unmarshal([]byte(c.body), &in); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(storedPlan{Interests: in.Interests})
		var back storedPlan
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if (back.Interests == nil) != c.none || len(back.Interests) != c.n {
			t.Errorf("%s stored as %+v", c.body, back.Interests)
		}
	}
}

// Run ads takes the owner's radius for Meta, inside the limits.
func TestRunAdsRadius(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	h, _ := boostFormHandler(t, db, tid, "Nairobi")
	for radius, want := range map[int]string{0: "Nairobi and 45 km around it", 30: "Nairobi and 30 km around it", 200: "Nairobi and 65 km around it"} {
		p, err := h.waPlan(context.Background(), tid, vid, 5000, 7, "Nairobi", radius, "")
		if err != nil {
			t.Fatal(err)
		}
		if p.Area != want {
			t.Errorf("radius %d: %q, want %q", radius, p.Area, want)
		}
	}
	// The plan holds the video's own words; the launch sends the written ad text.
	p, err := h.waPlan(context.Background(), tid, vid, 5000, 7, "Nairobi", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if in := p.launchInput(context.Background(), h); in.Message != "Soft skin in a week, made in Nairobi." || p.Input.Message == in.Message {
		t.Fatalf("launch text %q, plan text %q", in.Message, p.Input.Message)
	}
}
