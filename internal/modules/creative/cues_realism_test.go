package creative

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func TestDefaultLocalCuesCarryRealismAndKenyanStreets(t *testing.T) {
	var c localCues
	if err := json.Unmarshal([]byte(DefaultLocalCues), &c); err != nil {
		t.Fatal(err)
	}
	ke, ok := c.Streets["KE"]
	if !ok || !strings.Contains(ke.Line, "partly covered") || len(ke.Match) == 0 {
		t.Fatalf("the Kenyan street rule hides plates: %+v", ke)
	}
	if c.Realism == "" {
		t.Fatal("a realism line is set by default")
	}
	// Words the ai's overlay filter drops (numbers, signs, text, showing) never appear, so the
	// lines reach the image prompt.
	words := regexp.MustCompile(`(?i)\b(numbers?|signs?|text|showing)\b`)
	if m := words.FindString(ke.Line + " " + c.Realism); m != "" {
		t.Fatalf("the default lines must not use %q", m)
	}
}

// The owner's scene rules (2026-12-05): five fingers, a phone in use lit and the right way up,
// recent Kenyan vehicles with plates partly hidden, and a payment shown in the business's setting.
func TestDefaultSceneRulesCoverTheAITells(t *testing.T) {
	var c localCues
	if err := json.Unmarshal([]byte(DefaultLocalCues), &c); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"five fingers": false, "right way up": false, "decades-old": false, "partly hidden": false, "never inside a vehicle": false}
	words := regexp.MustCompile(`(?i)\b(icons?|logos?|buttons?|contacts?|qr|previews?|numbers?|placeholders?|links?|signs?|signage|banners?|captions?|text|writing|lettering|headline|displaying|showing)\b`)
	for _, r := range c.SceneRules {
		if len(r.Match) == 0 || r.Line == "" || len([]rune(r.Line)) > 600 {
			t.Fatalf("rule %+v", r)
		}
		if m := words.FindString(r.Line); m != "" {
			t.Fatalf("the ai's overlay filter would drop %q from %q", m, r.Line)
		}
		for k := range want {
			if strings.Contains(r.Line, k) {
				want[k] = true
			}
		}
		if strings.Contains(r.Line, "payment is the subject") && (len(r.Drop) == 0 || len(r.Shots) != 1 || r.Shots[0] != "b_roll") {
			t.Fatalf("the payment rule drops the commute from b-roll only: %+v", r)
		}
	}
	for k, ok := range want {
		if !ok {
			t.Fatalf("no default scene rule says %q", k)
		}
	}
}
