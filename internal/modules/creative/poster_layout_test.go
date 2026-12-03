package creative

import (
	"strings"
	"testing"
)

func TestCleanPosterLayout(t *testing.T) {
	l, rows, a := cleanPosterLayout(" List ", []string{" 1  sign ", "", "2", "3", "4", "5", "6"}, "Signs")
	if l != "list" || len(rows) != 5 || rows[0] != "1 sign" || a != "Signs" {
		t.Fatalf("got %q %v %q", l, rows, a)
	}
	if l, rows, _ := cleanPosterLayout("teaser", []string{"x"}, ""); l != "teaser" || rows != nil {
		t.Fatalf("a teaser draws no rows: %q %v", l, rows)
	}
	if l, _, _ := cleanPosterLayout("product_hero", nil, ""); l != "hero" {
		t.Fatalf("product_hero = %q", l)
	}
	if l, rows, _ := cleanPosterLayout("combo", []string{"Aloe Vera Gel - gut support", "Use: one capful daily"}, ""); l != "combo" || len(rows) != 2 {
		t.Fatalf("a combo keeps its products and how-to-use rows: %q %v", l, rows)
	}
	if l, rows, a := cleanPosterLayout("Keyword DM", []string{"x"}, "ALOE"); l != "keyword_dm" || rows != nil || a != "ALOE" {
		t.Fatalf("keyword DM: %q %v %q", l, rows, a)
	}
	if l, _, a := cleanPosterLayout("magazine", nil, strings.Repeat("x", 41)); l != "" || a != "" {
		t.Fatalf("unknown layout or long accent kept: %q %q", l, a)
	}
}

func TestPosterSeedKeepsLayout(t *testing.T) {
	seed := cleanPosterSeed(map[string]any{"prompt": "A hall", "layout": "event", "points": []any{"Sat 14 Dec", "Kisumu", "2pm"}, "accent_word": "Free"})
	if seed["layout"] != "event" || len(strs(seed["points"])) != 3 || seed["accent_word"] != "Free" {
		t.Fatalf("seed = %v", seed)
	}
	plain := cleanPosterSeed(map[string]any{"prompt": "A hall"})
	if _, ok := plain["layout"]; ok {
		t.Fatalf("an empty layout is left out: %v", plain)
	}
}
