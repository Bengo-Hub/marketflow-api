package creative

import (
	"regexp"
	"strings"
)

// Item 36 (owner, 2026-12-03): "Schedule these posts" on a marketing team result opens each post
// in the Studio as a draft. The post reaches the brief as metadata.post_seed (marketflow-ui
// lib/studio/post-seed.ts): the caption the owner will post, what the picture shows, and the
// facts the writer could not confirm. Only these fields, trimmed to the platforms' limits, are kept.

// postSeedPlatforms are the platforms a team post can name; anything else is dropped.
var postSeedPlatforms = map[string]bool{"facebook": true, "instagram": true, "tiktok": true, "youtube": true,
	"linkedin": true, "x": true, "whatsapp": true, "google": true}

// needNote is a "[NEED: ...]" note the writer left; it never goes into a caption.
var needNote = regexp.MustCompile(`\s*\[NEED:[^\]]*\]`)

// cleanPostSeed keeps caption (required, at most 2200 characters, "[NEED: ...]" notes taken out),
// visual (500), a known platform and up to 5 needs (200 each); nil when there is no caption.
func cleanPostSeed(raw any) map[string]any {
	in, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	clip := func(s string, max int) string {
		s = strings.TrimSpace(s)
		if r := []rune(s); len(r) > max {
			s = strings.TrimSpace(string(r[:max]))
		}
		return s
	}
	str := func(k string) string {
		s, _ := in[k].(string)
		return s
	}
	caption := clip(needNote.ReplaceAllString(str("caption"), ""), 2200)
	if caption == "" {
		return nil
	}
	out := map[string]any{"caption": caption}
	if v := clip(needNote.ReplaceAllString(str("visual"), ""), 500); v != "" {
		out["visual"] = v
	}
	if p := strings.ToLower(strings.TrimSpace(str("platform"))); postSeedPlatforms[p] {
		out["platform"] = p
	}
	if list, ok := in["needs"].([]any); ok {
		needs := make([]any, 0, 5)
		for _, n := range list {
			s, _ := n.(string)
			if s = clip(s, 200); s != "" && len(needs) < 5 {
				needs = append(needs, s)
			}
		}
		if len(needs) > 0 {
			out["needs"] = needs
		}
	}
	return out
}
