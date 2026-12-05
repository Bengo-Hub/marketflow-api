package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Video defaults (owner, 2026-12-05): a new video ad starts from the business's market, not from
// "any". The Studio form and the autopilot read the same defaults, so both make the same ad when
// the owner leaves a choice alone: the size, the voice accent of the brand's country, and a few
// honest tactics for the goal.
const (
	// VoiceAccentKey is a free-text accent override, tenant first then platform ("kenyan").
	VoiceAccentKey = "creative.voice_accent"
	// VoiceAccentByCountryKey is a JSON map of ISO country code to accent (platform).
	VoiceAccentByCountryKey = "creative.voice_accent_by_country"
	// DefaultTacticsKey is a JSON map of objective to tactic keys (marketflow-ai GET /os/tactics).
	DefaultTacticsKey = "creative.default_tactics_by_objective"
)

// defaultVoiceAccent is the accent by country while the platform sets none. The words match the
// voice library's accent labels; marketflow-ai picks the closest voice when none matches exactly.
var defaultVoiceAccent = map[string]string{
	"KE": "kenyan", "UG": "east african", "TZ": "east african", "RW": "east african",
	"NG": "nigerian", "GH": "ghanaian", "ZA": "south african",
}

// defaultTactics are the moves by objective while the platform sets none. Urgency and the cost of
// waiting are never defaults: they are honest only with a real deadline or offer, which the owner
// chooses.
var defaultTactics = map[string][]string{
	"sales":     {"pain_hook", "demo", "strong_cta"},
	"leads":     {"educate_then_cta", "social_proof", "strong_cta"},
	"awareness": {"curiosity", "story", "identity"},
	"traffic":   {"curiosity", "demo", "strong_cta"},
}

// VideoDefaults is what a new video ad uses when the owner leaves a choice alone.
type VideoDefaults struct {
	Format      string   `json:"format"`
	VoiceAccent string   `json:"voice_accent,omitempty"`
	Tactics     []string `json:"tactics,omitempty"`
}

// VideoDefaultsFor reads the defaults for a tenant and goal (sales when the goal is unknown).
func (s *Service) VideoDefaultsFor(ctx context.Context, tenantID uuid.UUID, objective string) VideoDefaults {
	return VideoDefaults{
		Format:      videoDefaultFormat(ctx, s.db, tenantID),
		VoiceAccent: byMarket(ctx, s.db, tenantID, VoiceAccentKey, VoiceAccentByCountryKey, defaultVoiceAccent),
		Tactics:     tacticsFor(objective, svcconfig.Value(ctx, s.db, tenantID, DefaultTacticsKey)),
	}
}

// tacticsFor picks the goal's tactics from the setting's map, else the built-in ones; at most 4,
// as the Studio allows.
func tacticsFor(objective, setting string) []string {
	obj := strings.ToLower(strings.TrimSpace(objective))
	if _, ok := defaultTactics[obj]; !ok {
		obj = "sales"
	}
	var m map[string][]string
	if raw := strings.TrimSpace(setting); raw != "" && json.Unmarshal([]byte(raw), &m) == nil && len(m[obj]) > 0 {
		out := make([]string, 0, 4)
		for _, k := range m[obj] {
			if k = strings.TrimSpace(k); k != "" && len(out) < 4 {
				out = append(out, k)
			}
		}
		return out
	}
	return append([]string(nil), defaultTactics[obj]...)
}

// VideoDefaults handles GET /api/v1/creative/video-defaults?objective=: the size, accent and
// tactics a new video ad gets when the owner leaves them alone.
// @Summary The video ad defaults for this business
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param objective query string false "sales, leads, awareness or traffic"
// @Success 200 {object} VideoDefaults
// @Security bearerAuth
// @Router /creative/video-defaults [get]
func (h *Handler) VideoDefaults(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	httpapi.JSON(w, http.StatusOK, h.svc.VideoDefaultsFor(r.Context(), tid, r.URL.Query().Get("objective")))
}

// WithVideoDefaults fills the accent and tactics a video ad made without the Studio form leaves
// empty (the autopilot, an agent's proposal), from the brief's goal, so it matches what the form
// would have started from. A chosen voice keeps its own accent.
func (s *Service) WithVideoDefaults(ctx context.Context, tenantID, briefID uuid.UUID, in VideoAdInput) VideoAdInput {
	objective, briefMoves := "", false
	if b, err := s.brief(ctx, tenantID, briefID); err == nil {
		objective = b.Objective
		// The brief's own tactics or remix (a proposal's) are kept.
		briefMoves = len(tacticsOf(nil, b.Metadata)) > 0 || remixOf(nil, b.Metadata) != nil
	}
	d := s.VideoDefaultsFor(ctx, tenantID, objective)
	if in.VoiceAccent == "" && in.Voice == "" {
		in.VoiceAccent = d.VoiceAccent
	}
	if !briefMoves && len(in.Tactics) == 0 && len(in.Remix) == 0 && in.RemixFrom == "" {
		in.Tactics = d.Tactics
	}
	return in
}
