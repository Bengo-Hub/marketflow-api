package learning

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestSummariseJudgesOnlyEnoughLeads(t *testing.T) {
	hooks := []Group{
		{Name: "Dry skin?", Spend: 1000, Leads: 10},
		{Name: "Soft skin in 7 days", Spend: 3000, Leads: 10},
		{Name: "Lucky guess", Spend: 10, Leads: 1}, // too few leads to judge
		{Name: "Middle", Spend: 2000, Leads: 10},
	}
	tiers := []Group{{Name: "template", Spend: 2000, Leads: 10}, {Name: "presenter", Spend: 900, Leads: 10}}
	offerings := []Group{{Name: "Aloe gel", Spend: 1000, Leads: 20, Sales: 2}, {Name: "Soap", Spend: 500, Leads: 2, Sales: 5}}
	got := Summarise(hooks, tiers, offerings, "KES", 3, 60)
	all := strings.Join(got, "\n")
	for _, want := range []string{
		`Best hook in the last 60 days: "Dry skin?", 10 leads at KES 100 each (the dearest hook cost KES 300 a lead).`,
		`Second best hook: "Middle", KES 200 a lead.`,
		"By video type: presenter videos KES 90 a lead, template videos KES 200 a lead.",
		"Cheapest leads: Aloe gel at KES 50 each.",
		"Most sales from ads: Soap, 5 sales from 2 leads.",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in\n%s", want, all)
		}
	}
	if strings.Contains(all, "Lucky guess") || len(got) > maxLines {
		t.Fatalf("got %v", got)
	}
}

func TestSummariseEmpty(t *testing.T) {
	if got := Summarise(nil, nil, nil, "KES", 3, 60); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestResultLines(t *testing.T) {
	meta := map[string]any{ResultsKey: map[string]any{"lines": []any{"a", " ", "b"}}}
	if got := ResultLines(meta); len(got) != 2 || got[1] != "b" {
		t.Fatalf("got %v", got)
	}
	if ResultLines(map[string]any{}) != nil {
		t.Fatal("none must be nil")
	}
}

func TestHookAndTier(t *testing.T) {
	v := &ent.CreativeVersion{Kind: "video_ad", Copy: map[string]any{"script": map[string]any{"hooks": []any{"  Dry   skin? "}}},
		Metadata: map[string]any{"video_kind": "presenter_premium"}}
	if hookOf(v) != "Dry skin?" || tierOf(v) != "presenter premium" {
		t.Fatalf("hook %q tier %q", hookOf(v), tierOf(v))
	}
	poster := &ent.CreativeVersion{Kind: "poster", Copy: map[string]any{"headline": "Big sale"}}
	if hookOf(poster) != "Big sale" || tierOf(poster) != "poster" {
		t.Fatalf("hook %q tier %q", hookOf(poster), tierOf(poster))
	}
}

func TestCommas(t *testing.T) {
	for in, want := range map[float64]string{0: "0", 999: "999", 1250.4: "1,250", 1234567: "1,234,567", -1500: "-1,500"} {
		if got := commas(in); got != want {
			t.Errorf("commas(%v) = %q, want %q", in, got, want)
		}
	}
}
