package svcconfig

import "testing"

// Vera's voice is light humour with mirroring on unless a row says otherwise (owner, 2026-12-22);
// a value it does not know never changes it.
func TestVoiceFrom(t *testing.T) {
	cases := map[string]struct {
		in   map[string]any
		want Voice
	}{
		"unset":          {nil, Voice{Humour: HumourLight, MirrorLanguage: true}},
		"humour off":     {map[string]any{"humour": "off"}, Voice{Humour: HumourOff, MirrorLanguage: true}},
		"mirroring off":  {map[string]any{"mirror_language": false}, Voice{Humour: HumourLight, MirrorLanguage: false}},
		"unknown humour": {map[string]any{"humour": "loud", "mirror_language": "no"}, DefaultVoice()},
	}
	for name, c := range cases {
		if got := VoiceFrom(c.in); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}
