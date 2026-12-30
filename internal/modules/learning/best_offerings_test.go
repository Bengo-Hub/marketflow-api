package learning

import (
	"slices"
	"testing"
	"time"
)

func TestBestOfferings(t *testing.T) {
	for _, c := range []struct {
		name string
		list []Group
		want []string
	}{
		{"cheaper leads", []Group{{Name: "Gel", Spend: 1000, Leads: 20}, {Name: "Soap", Spend: 1000, Leads: 5}}, []string{"Gel"}},
		{"about the same", []Group{{Name: "Gel", Spend: 1000, Leads: 11}, {Name: "Soap", Spend: 1000, Leads: 10}}, nil},
		{"too few leads", []Group{{Name: "Gel", Spend: 10, Leads: 2}, {Name: "Soap", Spend: 1000, Leads: 10}}, nil},
		{"nothing to compare with", []Group{{Name: "Gel", Spend: 1000, Leads: 20}}, nil},
		{"sales decide over leads", []Group{{Name: "Gel", Spend: 1000, Leads: 40, Sales: 3}, {Name: "Soap", Spend: 1000, Leads: 10, Sales: 9}}, []string{"Soap"}},
		{"best first", []Group{{Name: "Gel", Spend: 1000, Leads: 20}, {Name: "Soap", Spend: 1000, Leads: 30}, {Name: "Balm", Spend: 2000, Leads: 3}}, []string{"Soap", "Gel"}},
	} {
		if got := bestOfferings(c.list, 3); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBestOfferingsReadsOnlyFreshResults(t *testing.T) {
	now := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	meta := func(age int) map[string]any {
		return map[string]any{ResultsKey: map[string]any{"best_offerings": []any{"Gel"}, "window_days": 60.0,
			"computed_at": now.AddDate(0, 0, -age).Format(time.RFC3339)}}
	}
	if got := BestOfferings(meta(1), now); !slices.Equal(got, []string{"Gel"}) {
		t.Fatalf("fresh: %v", got)
	}
	if got := BestOfferings(meta(61), now); got != nil {
		t.Fatalf("old results still count: %v", got)
	}
	if got := BestOfferings(nil, now); got != nil {
		t.Fatalf("none: %v", got)
	}
}
