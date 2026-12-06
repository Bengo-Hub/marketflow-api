package learning

import (
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestSumWorksOutTheRates(t *testing.T) {
	c := Sum([]AdNumbers{
		{AdID: "a2", Impressions: 1000, Clicks: 20, Views3s: 300, ThruPlays: 60, Res: 2, Spend: 100, Currency: "KES"},
		{AdID: "a1", Impressions: 1000, Clicks: 10, Views3s: 100, ThruPlays: 20, Res: 0, Spend: 50},
	}, time.Unix(0, 0))
	if c.Impressions != 2000 || c.CTR != 0.015 || c.View3sRate != 0.2 || c.HoldRate != 0.2 || c.CostPerResult != 75 || c.Currency != "KES" {
		t.Fatalf("sum %+v", c)
	}
	if c.AdIDs[0] != "a1" {
		t.Fatalf("ad ids sorted: %v", c.AdIDs)
	}
	if z := Sum(nil, time.Now()); z.CTR != 0 || z.HoldRate != 0 || z.CostPerResult != 0 {
		t.Fatalf("no numbers, no rates: %+v", z)
	}
}

func TestVersionInsightsAndTotal(t *testing.T) {
	meta := map[string]any{InsightsKey: map[string]any{
		"c1": map[string]any{"impressions": 1000.0, "clicks": 10.0, "views_3s": 200.0, "thruplays": 50.0, "results": 1.0, "spend": 40.0, "currency": "KES"},
		"c2": map[string]any{"impressions": 500.0, "views_3s": 100.0, "spend": 10.0, "currency": "KES", "paused": true},
		"c3": map[string]any{"impressions": 9999.0, "spend": 5.0, "currency": "USD"},
	}}
	by := VersionInsights(meta)
	if len(by) != 3 {
		t.Fatalf("by campaign %+v", by)
	}
	tot := Total(by)
	if tot.Impressions != 1500 || tot.Results != 1 || tot.CostPerResult != 50 || !tot.Paused {
		t.Fatalf("total in one currency, paused kept: %+v", tot)
	}
}

func TestRankWinnersAndLines(t *testing.T) {
	list := []Winner{
		{Hook: "Too small", CreativeInsights: CreativeInsights{Impressions: 200, Results: 9, CostPerResult: 1}},
		{Hook: "Held them", CreativeInsights: CreativeInsights{Impressions: 5000, View3sRate: 0.4, HoldRate: 0.3}},
		{Hook: "Cheap leads", CreativeInsights: CreativeInsights{Impressions: 3000, Results: 6, CostPerResult: 40, Currency: "KES", CTR: 0.019, View3sRate: 0.31, HoldRate: 0.14}},
		{Hook: "Dear leads", CreativeInsights: CreativeInsights{Impressions: 3000, Results: 2, CostPerResult: 300}},
		{Hook: "Lost the A/B", CreativeInsights: CreativeInsights{Impressions: 3000, Results: 5, CostPerResult: 10, Paused: true}},
		{Hook: "Fourth", CreativeInsights: CreativeInsights{Impressions: 3000, View3sRate: 0.1}},
	}
	got := rankWinners(list)
	if len(got) != maxWinners || got[0].Hook != "Cheap leads" || got[1].Hook != "Dear leads" || got[2].Hook != "Held them" {
		t.Fatalf("ranked %+v", got)
	}
	line := WinnerLine(got[0])
	for _, want := range []string{`hook "Cheap leads"`, "3 s view rate 31%", "hold 14%", "CTR 1.9%", "6 results at KES 40 each"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q lacks %q", line, want)
		}
	}
}

func TestWinnerLinesAndChosenHook(t *testing.T) {
	meta := map[string]any{ResultsKey: map[string]any{"lines": []any{"x"}, "winners": []any{"w1", "", "w2"}}}
	if got := WinnerLines(meta); len(got) != 2 || got[1] != "w2" {
		t.Fatalf("winners %v", got)
	}
	if WinnerLines(map[string]any{}) != nil {
		t.Fatal("none stored")
	}
	v := &ent.CreativeVersion{
		Copy:     map[string]any{"script": map[string]any{"hooks": []any{"First hook"}}},
		Metadata: map[string]any{"hook_scores": []any{map[string]any{"hook": "First hook"}, map[string]any{"hook": "Chosen hook", "chosen": true}}},
	}
	if got := hookOf(v); got != "Chosen hook" {
		t.Fatalf("the hook the ad opened on: %q", got)
	}
	// Hook B keeps its parent's scores, but what it opens on is its own hook.
	v.Metadata["hook_variant"] = "Why did it stop?"
	v.Copy["script"].(map[string]any)["scenes"] = []any{map[string]any{"voiceover": "[warm] Why did it stop? We know."}}
	if got := hookOf(v); got != "Why did it stop?" {
		t.Fatalf("hook B's own opening: %q", got)
	}
	// A music-only ad opens on its caption.
	v.Copy["script"].(map[string]any)["scenes"] = []any{map[string]any{"voiceover": "", "caption": "First hook"}}
	if got := hookOf(v); got != "First hook" {
		t.Fatalf("the caption's hook: %q", got)
	}
	delete(v.Copy["script"].(map[string]any), "scenes")
	v.Metadata = nil
	if got := hookOf(v); got != "First hook" {
		t.Fatalf("without scores the first hook: %q", got)
	}
}
