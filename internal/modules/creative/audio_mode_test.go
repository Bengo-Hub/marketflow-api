package creative

import (
	"reflect"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestCleanAudioMode(t *testing.T) {
	cases := []struct {
		in         string
		preWritten bool
		want       string
		ok         bool
	}{
		{"", false, AudioModeMusic, true}, // music only is the default (owner, 2026-12-05)
		{"", true, AudioModeMusicVoice, true},
		{" Music ", false, AudioModeMusic, true},
		{"music_voice", false, AudioModeMusicVoice, true},
		{"voice", false, "", false},
	}
	for _, c := range cases {
		got, ok := cleanAudioMode(c.in, c.preWritten)
		if got != c.want || ok != c.ok {
			t.Errorf("cleanAudioMode(%q, %v) = %q %v", c.in, c.preWritten, got, ok)
		}
	}
	// A version made before modes keeps its narrator.
	if audioModeOf(map[string]any{}) != AudioModeMusicVoice || audioModeOf(map[string]any{metaAudioMode: "odd"}) != AudioModeMusicVoice ||
		audioModeOf(map[string]any{metaAudioMode: AudioModeMusic}) != AudioModeMusic {
		t.Fatal("audioModeOf")
	}
}

func TestVideoAdInputAudioMode(t *testing.T) {
	in := VideoAdInput{PhotoURLs: []string{"https://x/p.jpg"}, Language: "en"}
	if err := in.validate(&ent.CreativeBrief{Language: "en"}); err != nil || in.AudioMode != AudioModeMusic {
		t.Fatalf("default mode = %q %v", in.AudioMode, err)
	}
	in.AudioMode = "loud"
	if err := in.validate(&ent.CreativeBrief{Language: "en"}); err == nil {
		t.Fatal("an unknown mode is refused")
	}
}

// A music-only script may have no narration at all; a narrated one still needs words.
func TestVideoScriptMusicOnly(t *testing.T) {
	v := &VideoScript{Scenes: []ScriptScene{
		{ID: "s1", Shot: "product_clip", Caption: "One link, zero duplicates", DurationS: 3},
		{ID: "s2", Shot: "end_card", Caption: "Create your list", DurationS: 3},
	}}
	if err := v.validate(1, 0, VideoTemplate, true); err != nil {
		t.Fatalf("music-only script: %v", err)
	}
	if err := v.validate(1, 0, VideoTemplate, false); err == nil {
		t.Fatal("a narrated script without words is refused")
	}
}

func TestLogoFallbacks(t *testing.T) {
	got := logoFallbacks("https://dead/logo.png", "https://acc/logo.png", "", "https://dead/logo.png", "ftp://x", "https://acc/logo.png", "https://brief/logo.png")
	want := []string{"https://acc/logo.png", "https://brief/logo.png"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("logoFallbacks = %v", got)
	}
	if logoFallbacks("", "") != nil {
		t.Fatal("no candidates: none")
	}
}
