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
