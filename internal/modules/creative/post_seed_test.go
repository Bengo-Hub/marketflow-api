package creative

import (
	"strings"
	"testing"
)

// A person's post_seed keeps only the post's caption, picture note, platform and open questions;
// "[NEED: ...]" notes never reach the caption, and a seed without a caption is dropped.
func TestPersonPostSeed(t *testing.T) {
	got := personBriefMetadata(map[string]any{
		"post_seed": map[string]any{
			"caption":  " Fresh shea butter, made in Kisumu [NEED: price per jar]. Order on WhatsApp. ",
			"visual":   "A jar on a sunny table",
			"platform": "Facebook",
			"needs":    []any{"price per jar", "", strings.Repeat("n", 300), "a", "b", "c", "d"},
			"evil":     "x",
		},
		"source": "marketing_team",
	})
	seed, _ := got["post_seed"].(map[string]any)
	if seed == nil || seed["caption"] != "Fresh shea butter, made in Kisumu. Order on WhatsApp." || seed["visual"] != "A jar on a sunny table" ||
		seed["platform"] != "facebook" || seed["evil"] != nil || got["source"] != nil {
		t.Fatalf("metadata = %+v", got)
	}
	needs, _ := seed["needs"].([]any)
	if len(needs) != 5 || needs[0] != "price per jar" || len(needs[1].(string)) != 200 {
		t.Fatalf("needs = %+v", needs)
	}
	if personBriefMetadata(map[string]any{"post_seed": map[string]any{"caption": "[NEED: everything]"}}) != nil {
		t.Fatal("a seed with only a NEED note has no caption and must be dropped")
	}
	if s := cleanPostSeed(map[string]any{"caption": "c", "platform": "myspace"}); s["platform"] != nil {
		t.Fatalf("unknown platform kept: %+v", s)
	}
}
