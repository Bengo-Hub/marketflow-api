package todayprompts

import (
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

func TestPlanForTiers(t *testing.T) {
	cfg := ReadConfig(nil)
	ents := func(n int) *subscriptions.Entitlements {
		return &subscriptions.Entitlements{Status: "ACTIVE", Limits: map[string]int{LimitKey: n}}
	}
	cases := []struct {
		name     string
		e        *subscriptions.Entitlements
		platform bool
		cfg      Config
		want     Plan
	}{
		{"starter", ents(1), false, cfg, Plan{Count: 1}},
		{"lite", ents(3), false, cfg, Plan{Count: 3}},
		{"unlimited", ents(-1), false, cfg, Plan{Count: 5}},
		{"older catalogue", &subscriptions.Entitlements{}, false, cfg, Plan{Count: 3}},
		{"no plan service", nil, false, cfg, Plan{Count: 3}},
		{"platform never blocked", ents(0), true, cfg, Plan{Count: 5, Platform: true}},
		{"config lowers", ents(5), false, Config{Count: 2}, Plan{Count: 2}},
		{"config never raises", ents(1), false, Config{Count: 4}, Plan{Count: 1}},
		{"demo is seeds only", &subscriptions.Entitlements{IsDemoBypass: true, Exempt: true, Limits: map[string]int{LimitKey: 1}}, false, cfg, Plan{Count: 1, Demo: true}},
	}
	for _, c := range cases {
		if got := PlanFor(c.e, c.platform, c.cfg); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestReadConfig(t *testing.T) {
	c := ReadConfig(map[string]any{"enabled": false, "time": "07:15", "model_class": "premium", "free_model_class": "bogus", "regen_max": 3.0, "count": 9.0})
	if c.Enabled || c.Time != 7*time.Hour+15*time.Minute || c.ModelClass != "premium" || c.FreeModelClass != "nano" || c.RegenMax != 3 || c.Count != 0 {
		t.Errorf("config = %+v", c)
	}
	if d := ReadConfig(nil); !d.Enabled || d.Time != 5*time.Hour+30*time.Minute || d.RegenMax != 2 {
		t.Errorf("defaults = %+v", d)
	}
}

func TestSeedsBySetAndSeason(t *testing.T) {
	platform := &ent.Tenant{Slug: "codevertex", BusinessType: "saas"}
	dec := Seeds(platform, "codevertex", time.December)
	if len(dec) < 3 || !strings.Contains(dec[0].Prompt, "Digitika Hub") {
		t.Fatalf("platform December seeds = %+v", dec)
	}
	if got := Seeds(platform, "codevertex", time.March); len(got) != 0 {
		t.Errorf("holiday seeds shown in March: %+v", got)
	}
	fbo := &ent.Tenant{Slug: "254200048131", Name: "Effy Onanda", BusinessType: "flp"}
	flp := Seeds(fbo, "codevertex", time.December)
	if len(flp) < 3 {
		t.Fatalf("FLP seeds = %d", len(flp))
	}
	for _, p := range flp {
		if strings.Contains(p.Prompt, "{{business}}") || p.Months != nil {
			t.Errorf("seed not filled: %+v", p)
		}
		if len([]rune(p.Prompt)) > 600 {
			t.Errorf("seed longer than the Studio box: %d", len([]rune(p.Prompt)))
		}
	}
	if !strings.Contains(flp[0].Prompt, "Effy Onanda") {
		t.Errorf("distributor name missing: %s", flp[0].Prompt)
	}
	hadia := Seeds(&ent.Tenant{Slug: "hadia", BusinessType: "generic"}, "codevertex", time.December)
	if len(hadia) < 3 || !strings.Contains(hadia[0].Prompt, "Hadia") {
		t.Errorf("hadia seeds = %+v", hadia)
	}
	if g := Seeds(&ent.Tenant{Slug: "shop", BusinessType: "generic"}, "codevertex", time.June); len(g) != 1 {
		t.Errorf("generic evergreen seeds in June = %d", len(g))
	}
}

func TestSeedsUseTheBusinessesOwnTown(t *testing.T) {
	kisumu := &ent.Tenant{Slug: "codevertex", BusinessType: "saas", Metadata: map[string]any{"business_city": "Kisumu"}}
	got := Seeds(kisumu, "codevertex", time.December)
	if !strings.Contains(got[0].Prompt, "parents in Kisumu") || !strings.Contains(got[0].Audience, "in Kisumu") {
		t.Errorf("town not filled: %+v", got[0])
	}
	none := Seeds(&ent.Tenant{Slug: "codevertex", BusinessType: "saas"}, "codevertex", time.December)
	if strings.Contains(none[0].Prompt, "{{place}}") || strings.Contains(none[0].Prompt, " in .") || !strings.Contains(none[0].Prompt, "Speak to parents.") {
		t.Errorf("no town should leave the phrase out: %s", none[0].Prompt)
	}
	for set, list := range seedSets {
		for _, p := range list {
			for _, town := range []string{"Nairobi", "Kisumu", "Mombasa", "Nakuru", "Eldoret"} {
				if strings.Contains(p.Prompt+p.Audience+p.Title, town) {
					t.Errorf("%s seed %q names %s; use {{place}}", set, p.Title, town)
				}
			}
		}
	}
}

func TestEverySeedFitsAndIsHonest(t *testing.T) {
	for set, list := range seedSets {
		for _, p := range list {
			if len([]rune(p.Prompt)) > 600 || len([]rune(p.Title)) > 60 || (p.Format != "video" && p.Format != "poster") {
				t.Errorf("%s seed %q breaks a limit", set, p.Title)
			}
			low := strings.ToLower(p.Prompt)
			for _, bad := range []string{"cures", "heals", "guaranteed", "—", "best in", "#", "% off"} {
				if strings.Contains(low, bad) {
					t.Errorf("%s seed %q says %q", set, p.Title, bad)
				}
			}
		}
	}
}
