package creative

import (
	"regexp"
	"strings"
)

// Tactics and remix (owner, 2026-12-02). The owner picks up to 4 marketing moves for an ad (the
// catalogue and the check against it live in marketflow-ai, GET /api/v1/os/tactics, so the list is
// kept in one place), and may give the structure and style of a working ad read from its link
// (POST /api/v1/os/remix). Both are kept on the version's metadata, or on the brief's for every ad
// of a brief or series slot, and sent with the script call.

const (
	metaTactics = "tactics"
	metaRemix   = "remix"
	// metaRemixSource marks a remix taken from a resource pool ("pool:<item id>").
	metaRemixSource = "remix_source"
	maxTactics  = 4
)

var tacticKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{1,39}$`)

// cleanTactics lower-cases, drops what is not a key and repeats. The caller refuses more than 4.
func cleanTactics(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, k := range in {
		k = strings.ToLower(strings.TrimSpace(k))
		if tacticKeyRe.MatchString(k) && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// remixFields are the labels a remix may carry (marketflow-ai team.RemixStyle).
var remixFields = map[string]int{"platform": 20, "format": 160, "hook_type": 160, "pacing": 160, "text_style": 160,
	"music_mood": 160, "cta_pattern": 160, "why": 160}

// cleanRemix keeps the known labels, short; nil when nothing usable is left.
func cleanRemix(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := map[string]any{}
	for k, n := range remixFields {
		if v := strings.TrimSpace(str(in[k])); v != "" {
			out[k] = excerpt(v, n)
		}
	}
	var shots []string
	for _, s := range strs(in["shot_order"]) {
		if s = strings.TrimSpace(s); s != "" && len(shots) < 7 {
			shots = append(shots, excerpt(s, 80))
		}
	}
	if len(shots) > 0 {
		out["shot_order"] = shots
	}
	if t := cleanTactics(strs(in["tactics"])); len(t) > 0 {
		if len(t) > maxTactics {
			t = t[:maxTactics]
		}
		out["tactics"] = t
	}
	if len(out) == 0 || (len(out) == 1 && out["platform"] != nil) {
		return nil
	}
	return out
}

// tacticsOf is the version's tactics, else the brief's.
func tacticsOf(versionMeta, briefMeta map[string]any) []string {
	if t := cleanTactics(strs(versionMeta[metaTactics])); len(t) > 0 {
		return capTactics(t)
	}
	return capTactics(cleanTactics(strs(briefMeta[metaTactics])))
}

// remixOf is the version's remix, else the brief's.
func remixOf(versionMeta, briefMeta map[string]any) map[string]any {
	if m, ok := versionMeta[metaRemix].(map[string]any); ok {
		if r := cleanRemix(m); r != nil {
			return r
		}
	}
	if m, ok := briefMeta[metaRemix].(map[string]any); ok {
		return cleanRemix(m)
	}
	return nil
}

func capTactics(t []string) []string {
	if len(t) > maxTactics {
		return t[:maxTactics]
	}
	return t
}
