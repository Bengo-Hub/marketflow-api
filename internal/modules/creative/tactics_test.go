package creative

import (
	"strings"
	"testing"
)

func TestTacticsAndRemixAreCleanedAndFallBackToTheBrief(t *testing.T) {
	if got := cleanTactics([]string{"Strong_CTA", "strong_cta", "bad key!", "story"}); strings.Join(got, ",") != "strong_cta,story" {
		t.Fatalf("got %v", got)
	}
	if cleanRemix(map[string]any{"platform": "instagram"}) != nil {
		t.Fatal("a remix with only the platform is not usable")
	}
	r := cleanRemix(map[string]any{"hook_type": "question", "shot_order": []any{"hook", "", "demo"}, "caption": "never kept",
		"tactics": []any{"educate_then_cta"}})
	if r["hook_type"] != "question" || len(r["shot_order"].([]string)) != 2 || r["caption"] != nil {
		t.Fatalf("got %v", r)
	}
	brief := map[string]any{metaTactics: []any{"demo"}, metaRemix: map[string]any{"pacing": "fast"}}
	if got := tacticsOf(map[string]any{}, brief); len(got) != 1 || got[0] != "demo" {
		t.Fatalf("the brief's tactics are the fallback: %v", got)
	}
	if got := tacticsOf(map[string]any{metaTactics: []string{"story"}}, brief); got[0] != "story" {
		t.Fatalf("the version's tactics win: %v", got)
	}
	if remixOf(nil, brief)["pacing"] != "fast" {
		t.Fatal("the brief's remix is the fallback")
	}
}
