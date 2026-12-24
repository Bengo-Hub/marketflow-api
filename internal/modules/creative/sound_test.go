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
	if call.Mood != "tense" || strings.Contains(string(raw), "transition_sounds") || strings.Contains(string(raw), "foley") {
		t.Fatalf("auto keeps the script's mood and sends no sound field: %s", raw)
	}
}

// The Sound panel on the script review (owner, 2026-12-24) switches the transition sounds and
// the foley on the version without touching an approved generation plan; the render and the
// quote send what it says.
func TestSoundPanelChoices(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	v, err := s.CreateVideoAd(ctx, tid, b.ID, VideoAdInput{})
	if err != nil {
		t.Fatal(err)
	}
	ai := &fakeJobs{jobs: map[string]string{}, scriptBody: scriptReply, tenant: tid.String()}
	srv := ai.server(t, "svc-key")
	r := NewRenderer(db, srv.URL, "svc-key", zap.NewNop())
	r.Tick(ctx)
	got, _ := s.GetVersion(ctx, tid, v.ID)
	if got.Status != StatusScriptReady {
		t.Fatalf("status %s", got.Status)
	}
	meta := copyMap(got.Metadata)
	meta[metaGenerationPlan] = map[string]any{"approved_at": "2026-12-24T08:00:00Z", "fingerprint": PlanFingerprint(got)}
	if _, err := db.CreativeVersion.UpdateOneID(got.ID).SetMetadata(meta).Save(ctx); err != nil {
		t.Fatal(err)
	}

	bad := "loud"
	if _, err := s.UpdateScript(ctx, tid, v.ID, ScriptInput{Sound: &SoundChoice{Foley: &bad}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad foley value: %v", err)
	}
	off := " Off "
	got, err = s.UpdateScript(ctx, tid, v.ID, ScriptInput{Sound: &SoundChoice{Foley: &off, TransitionSounds: &off}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata[metaFoley] != SoundOff || got.Metadata[metaSound] != SoundOff || !planApproved(got) {
		t.Fatalf("after the sound panel: %v (plan approved %v)", got.Metadata, planApproved(got))
	}
	call := r.adCallFor(ctx, got, VideoScript{}, false)
	if raw, _ := json.Marshal(call); call.Foley != SoundOff || !strings.Contains(string(raw), `"foley":"off"`) || call.TransitionSounds != SoundOff {
		t.Fatalf("render call: %s", raw)
	}

	auto := "auto"
	got, _ = s.UpdateScript(ctx, tid, v.ID, ScriptInput{Sound: &SoundChoice{Foley: &auto}})
	if _, ok := got.Metadata[metaFoley]; ok || got.Metadata[metaSound] != SoundOff {
		t.Fatalf("foley back to auto, transition sounds kept: %v", got.Metadata)
	}
	if call := r.adCallFor(ctx, got, VideoScript{}, false); call.Foley != "" {
		t.Fatalf("auto foley sent %q", call.Foley)
	}
}
