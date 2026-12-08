package creative

// The owner's sound choices on a new video ad (drama plan Phase 2): transition sounds on or off,
// and a music mood for the generated score. Both live in version metadata; marketflow-ai reads
// them from the render call (adCall.TransitionSounds and adCall.Mood).

// Sound choices.
const (
	SoundAuto = "auto"
	SoundOff  = "off"
)

// Version metadata keys.
const (
	metaSound     = "sound"
	metaMusicMood = "music_mood"
)

// MusicMoods are the moods the new ad form offers; the writer's own mood is used without one.
var MusicMoods = []string{"upbeat", "calm", "warm", "dramatic", "playful", "inspiring"}

var musicMoods = func() map[string]bool {
	m := map[string]bool{}
	for _, x := range MusicMoods {
		m[x] = true
	}
	return m
}()
