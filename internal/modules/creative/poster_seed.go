package creative

import "strings"

// Item 20 audit (2026-12-03): the marketing team's poster brief reaches the Studio as the brief's
// metadata.poster_seed (marketflow-ui lib/studio/poster-seed.ts), which the poster form starts from.
// The person allowlist used to drop it, so a poster asked of the team opened an empty form. Only
// these fields, trimmed to the form's own limits, are kept.

var posterSeedFormats = map[string]bool{"1920x1080": true, "1080x1080": true, "1080x1350": true, "1080x1920": true}

// cleanPosterSeed keeps prompt (required, at most 2000 characters), headline, subline and cta (200
// each) and a known format; nil when there is no prompt.
func cleanPosterSeed(raw any) map[string]any {
	in, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	text := func(k string, max int) string {
		s, _ := in[k].(string)
		s = strings.TrimSpace(s)
		if r := []rune(s); len(r) > max {
			s = string(r[:max])
		}
		return s
	}
	prompt := text("prompt", 2000)
	if prompt == "" {
		return nil
	}
	out := map[string]any{"prompt": prompt}
	for _, k := range []string{"headline", "subline", "cta"} {
		if s := text(k, 200); s != "" {
			out[k] = s
		}
	}
	if f, _ := in["format"].(string); posterSeedFormats[f] {
		out["format"] = f
	}
	// The layout, its rows and the accent word reach the poster form too (decisions log 164).
	layout, _ := in["layout"].(string)
	accent, _ := in["accent_word"].(string)
	l, rows, a := cleanPosterLayout(layout, strs(in["points"]), accent)
	setPosterLayout(out, l, rows, a)
	return out
}
