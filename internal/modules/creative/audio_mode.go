package creative

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// Audio modes of a video ad (owner, 2026-12-05): music only, the default, has no narrator (the
// captions carry the message over the music, and only a presenter speaks in its own scenes); music
// and voice is the narrated ad, the music lifting between lines and ducking under them. The mode is
// stored in the version's metadata and sent with the script, the quote and the render
// (marketflow-ai media/audio_mode.go).
const (
	AudioModeMusic      = "music"
	AudioModeMusicVoice = "music_voice"
	metaAudioMode       = "audio_mode"
)

// cleanAudioMode is a request's mode: "" takes the default, music only, except for a script the
// team already wrote for a narrator (a WhatsApp request), which keeps its voice. ok is false for
// an unknown mode.
func cleanAudioMode(mode string, preWritten bool) (string, bool) {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case AudioModeMusic, AudioModeMusicVoice:
		return m, true
	case "":
		if preWritten {
			return AudioModeMusicVoice, true
		}
		return AudioModeMusic, true
	}
	return "", false
}

// audioModeOf is a version's mode. A version made before modes existed has none and was written
// for a narrator, so it keeps its voice.
func audioModeOf(meta map[string]any) string {
	if m, ok := cleanAudioMode(str(meta[metaAudioMode]), true); ok {
		return m
	}
	return AudioModeMusicVoice
}

// logoFallbacks are the logos marketflow-ai tries, in order, when the brand's own logo cannot be
// read (owner, 2026-12-05: the logo was rarely shown; hadia's profile logo link was dead): the
// account logo, then the brief's brand snapshot. Only http(s) links, none twice, never the
// primary itself.
func logoFallbacks(primary string, candidates ...string) []string {
	seen := map[string]bool{strings.TrimSpace(primary): true}
	var out []string
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if seen[c] || !(strings.HasPrefix(c, "https://") || strings.HasPrefix(c, "http://")) {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// brandLogoFallbacks are logoFallbacks for a tenant: its account logo and the brief's. A Forever
// tenant only ever carries the Forever logo (brandLogo), so it has none.
func brandLogoFallbacks(ctx context.Context, db *ent.Client, tenantID uuid.UUID, primary string, brief *ent.CreativeBrief) []string {
	var account, fromBrief string
	if t, err := db.Tenant.Get(ctx, tenantID); err == nil {
		if strings.EqualFold(t.BusinessType, tenant.BusinessTypeFLP) {
			return nil
		}
		account = shareddefaults.ReadAccount(t.Metadata).LogoURL
	}
	if brief != nil {
		brand, _ := brief.Metadata["brand"].(map[string]any)
		fromBrief = str(brand["logo_url"])
	}
	return logoFallbacks(primary, account, fromBrief)
}
