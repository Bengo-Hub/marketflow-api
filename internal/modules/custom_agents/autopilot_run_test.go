package custom_agents

import (
	"slices"
	"testing"
	"time"
)

func TestNextBriefRotation(t *testing.T) {
	cfg := okConfig()
	cfg.OfferingIDs = []string{"o1", "o2"}
	cfg.Languages = []string{"en", "sw"}
	cfg.VideoTiers = []string{"template"}
	offers := []map[string]any{{"name": "Blender"}, {"name": "Kettle"}}
	now := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)

	want := []struct{ name, lang string }{{"Blender", "en"}, {"Kettle", "en"}, {"Blender", "sw"}, {"Kettle", "sw"}, {"Blender", "en"}}
	for n, w := range want {
		b, err := NextBrief("a1", cfg, offers, nil, n, now)
		if err != nil {
			t.Fatal(err)
		}
		if b.Offering["name"] != w.name || b.Language != w.lang || b.Objective != "leads" || b.Metadata["autopilot_run"] != n {
			t.Fatalf("run %d: %+v", n, b)
		}
	}
}

// The products that do best get a second turn, and every product keeps its own.
func TestTurnsFollowTheResults(t *testing.T) {
	offers := func(names ...string) []map[string]any {
		var out []map[string]any
		for _, n := range names {
			out = append(out, map[string]any{"name": n})
		}
		return out
	}
	four := offers("Gel", "Soap", "Balm", "Drink")
	for _, c := range []struct {
		name   string
		offers []map[string]any
		best   []string
		want   []int
	}{
		{"no results", four, nil, []int{0, 1, 2, 3}},
		{"the first", four, []string{" gel "}, []int{0, 1, 0, 2, 3}},
		{"the last", four, []string{"Drink"}, []int{0, 3, 1, 2, 3}},
		{"not on the agent's list, and twice", four, []string{"Lamp", "Soap", "SOAP"}, []int{0, 1, 2, 1, 3}},
		{"at most half", four, []string{"Gel", "Soap", "Balm"}, []int{0, 1, 0, 2, 1, 3}},
		{"one product", offers("Gel"), []string{"Gel"}, []int{0}},
	} {
		if got := turns(c.offers, c.best); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNextBriefRefusesMissingOfferings(t *testing.T) {
	cfg := okConfig()
	cfg.OfferingIDs = []string{"o1", "o2"}
	if _, err := NextBrief("a1", cfg, []map[string]any{{"name": "Blender"}}, nil, 0, time.Now()); err == nil {
		t.Fatal("a missing offering snapshot must fail, not guess")
	}
	if _, err := NextBrief("a1", cfg, []map[string]any{{"name": ""}, {"name": "x"}}, nil, 0, time.Now()); err == nil {
		t.Fatal("an offering with no name must fail")
	}
}

// The month's sums use the most runs a month can hold, and the ceiling caps what fits.
func TestBuildDryRun(t *testing.T) {
	cfg := okConfig()
	cfg.CreditCap = 20
	b := RunBrief{Offering: map[string]any{"name": "Blender"}, Language: "en", Tier: "template"}
	d := BuildDryRun(cfg, b, 1, 9, 50, true)
	if d.Offering != "Blender" || d.RunsPerMonth != 5 || d.MonthlyDraftCredits != 5 || d.MonthlyFullCredits != 50 {
		t.Fatalf("weekly: %+v", d)
	}
	if d.DraftsWithinCeiling != 5 || d.AdsWithinCeiling != 2 {
		t.Fatalf("ceiling: %+v", d)
	}
	cfg.Cadence = "daily"
	if d := BuildDryRun(cfg, b, 1, 9, 50, true); d.RunsPerMonth != 31 || d.DraftsWithinCeiling != 20 {
		t.Fatalf("daily: %+v", d)
	}
	if d := BuildDryRun(cfg, b, 1, 9, 50, false); d.CreditsKnown || d.MonthlyFullCredits != 0 || d.Balance != -1 || d.Offering != "Blender" {
		t.Fatalf("unknown prices keep the preview without sums: %+v", d)
	}
}
