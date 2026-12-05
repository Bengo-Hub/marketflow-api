package creative

import "strings"

// metaHookScores holds the script's hook scores in version metadata (drama-grade ads, Phase 4).
const metaHookScores = "hook_scores"

// HookScore is one hook variant's score as marketflow-ai's POST /api/v1/internal/creative/script
// returns it (team.HookScore): each part 0 to 1, source "model" or "heuristic", and chosen on the
// hook the first scene opens on.
type HookScore struct {
	Hook      string  `json:"hook"`
	Stop      float64 `json:"stop"`
	Curiosity float64 `json:"curiosity"`
	Clarity   float64 `json:"clarity"`
	Honesty   float64 `json:"honesty"`
	Score     float64 `json:"score"`
	Source    string  `json:"source"`
	Chosen    bool    `json:"chosen,omitempty"`
}

// maxHookScores bounds what is kept: the writer gives three hooks, marketflow-ai scores five at most.
const maxHookScores = 5

// hookScoresMeta is the scores as stored in metadata: hooks with words only, at most five.
func hookScoresMeta(list []HookScore) []any {
	var out []any
	for _, h := range list {
		if strings.TrimSpace(h.Hook) == "" {
			continue
		}
		h.Hook = excerpt(h.Hook, 300)
		out = append(out, toMap(h))
		if len(out) == maxHookScores {
			break
		}
	}
	return out
}
