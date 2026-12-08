package creative

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// The owner's sound choices are checked and kept on the version. Transition sounds off goes with
// the render; the music mood becomes the script's mood when it is written, so the script's own
// mood picker shows it and a later change there is what the render uses.
func TestVideoAdSoundChoices(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	for name, in := range map[string]VideoAdInput{"sound": {Sound: "loud"}, "mood": {MusicMood: "sad trombone"}} {
		if _, err := s.CreateVideoAd(ctx, tid, b.ID, in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	v, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{Sound: " OFF ", MusicMood: "Calm"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Metadata[metaSound] != SoundOff || v.Metadata[metaMusicMood] != "calm" {
		t.Fatalf("kept: %v", v.Metadata)
	}

	ai := &fakeJobs{jobs: map[string]string{}, scriptBody: scriptReply, tenant: tid.String()}
	srv := ai.server(t, "svc-key")
	r := NewRenderer(db, srv.URL, "svc-key", zap.NewNop())
	r.Tick(ctx)
	got, _ := s.GetVersion(ctx, tid, v.ID)
	script, _ := got.Copy["script"].(map[string]any)
	if script["mood"] != "calm" {
		t.Fatalf("the form's mood seeds the script: %v", script["mood"])
	}

	call := r.adCallFor(ctx, got, VideoScript{Mood: "tense"}, false)
	raw, _ := json.Marshal(call)
	if call.TransitionSounds != SoundOff || call.Mood != "tense" || !strings.Contains(string(raw), `"transition_sounds":"off"`) {
		t.Fatalf("render call: %s", raw)
	}

	auto, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{})
	if err != nil {
		t.Fatal(err)
	}
	call = r.adCallFor(ctx, auto, VideoScript{Mood: "tense"}, false)
	raw, _ = json.Marshal(call)
	if call.Mood != "tense" || strings.Contains(string(raw), "transition_sounds") {
		t.Fatalf("auto keeps the script's mood and sends no sound field: %s", raw)
	}
}
