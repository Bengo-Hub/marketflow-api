package creative

import "strings"

// The owner's sound choices on a new video ad (drama plan Phase 2): transition sounds on or off,
// and a music mood for the generated score. Both live in version metadata; marketflow-ai reads
// them from the render call (adCall.TransitionSounds and adCall.Mood).

// Sound choices.
const (
	SoundAuto = "auto"
	SoundOff  = "off"
)

// Version metadata keys. metaSound is the transition sounds choice; metaFoley is the Foley
// choice (owner, 2026-12-24): "off" makes no sound from the clips' own picture (marketflow-ai
// media/foley.go).
const (
	metaSound     = "sound"
	metaMusicMood = "music_mood"
	metaFoley     = "foley"
)

// SoundChoice is the Sound panel's choices on a script waiting for review (owner, 2026-12-24),
// each auto or off; a field left out keeps its value. Neither shapes the generation plan, so an
// approved plan stands; the quote follows them, because it is built from the version.
type SoundChoice struct {
	TransitionSounds *string `json:"transition_sounds,omitempty"`
	Foley            *string `json:"foley,omitempty"`
}

// apply checks the choices and keeps them in the version's metadata.
func (c *SoundChoice) apply(meta map[string]any) error {
	if c == nil {
		return nil
	}
	for key, v := range map[string]*string{metaSound: c.TransitionSounds, metaFoley: c.Foley} {
		if v == nil {
			continue
		}
		switch s := strings.ToLower(strings.TrimSpace(*v)); s {
		case "", SoundAuto:
			delete(meta, key)
		case SoundOff:
			meta[key] = SoundOff
		default:
			return invalid(key + " must be auto or off")
		}
	}
	return nil
}

// MusicMoods are the moods the new ad form offers; the writer's own mood is used without one.
var MusicMoods = []string{"upbeat", "calm", "warm", "dramatic", "playful", "inspiring"}

var musicMoods = func() map[string]bool {
	m := map[string]bool{}
	for _, x := range MusicMoods {
		m[x] = true
	}
	return m
}()
