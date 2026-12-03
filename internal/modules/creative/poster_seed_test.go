package creative

import (
	"strings"
	"testing"
)

// A person's poster_seed keeps only the poster form's fields within its limits; one without a
// prompt is dropped, and system keys sent alongside are still cut.
func TestPersonPosterSeed(t *testing.T) {
	got := personBriefMetadata(map[string]any{
		"poster_seed": map[string]any{"prompt": " A jar of shea butter on a sunny Kisumu table ", "headline": strings.Repeat("h", 300),
			"cta": "Order on WhatsApp", "format": "1080x1350", "evil": "x"},
		"source": "marketing_team", "run_id": "r1",
	})
	seed, _ := got["poster_seed"].(map[string]any)
	if seed == nil || seed["prompt"] != "A jar of shea butter on a sunny Kisumu table" || len(seed["headline"].(string)) != 200 ||
		seed["format"] != "1080x1350" || seed["evil"] != nil || got["source"] != nil || got["run_id"] != nil {
		t.Fatalf("metadata = %+v", got)
	}
	if personBriefMetadata(map[string]any{"poster_seed": map[string]any{"headline": "no prompt"}}) != nil {
		t.Fatal("a seed without a prompt must be dropped")
	}
	if s := cleanPosterSeed(map[string]any{"prompt": "p", "format": "999x1"}); s["format"] != nil {
		t.Fatalf("unknown format kept: %+v", s)
	}
}
