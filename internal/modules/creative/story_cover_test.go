package creative

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestStoryCoverWords(t *testing.T) {
	bible := &StoryBible{Premise: "Amina's shop is failing. Then a stranger walks in.", Genre: "drama",
		Cast: []StoryCast{{Name: "Amina", Role: "the shop owner", Look: "woman in her 30s, braids"}}}
	ep := &SeriesPart{ID: "s1", Index: 2, Total: 5, Kind: SeriesKindStory, Stage: StoryEpisodeStage, Clue: "Who locked the till?",
		Next: "Episode 3 on Fri 12 Dec 18:00", Story: bible}
	w := storyCoverWords(CoverEpisode, "Amina's Shop", ep, "Why is the till empty?", "Then the door opened")
	if len(w.Variants) != 3 || w.Variants[0] != "Who locked the till?" || w.Subline != "Then the door opened" || w.CTA != "Watch episode 2" {
		t.Fatalf("episode words %+v", w)
	}
	// No script yet: the next episode's time takes the cliffhanger's place.
	if w := storyCoverWords(CoverEpisode, "Amina's Shop", ep, "", ""); w.Subline != "Episode 3 on Fri 12 Dec 18:00" {
		t.Fatalf("words without a script %+v", w)
	}
	fin := *ep
	fin.Stage, fin.Next, fin.CTA = StoryFinaleStage, "", "Order on WhatsApp"
	if w := storyCoverWords(CoverEpisode, "Amina's Shop", &fin, "", "It was her brother"); w.Subline != "The finale" || w.CTA != "Order on WhatsApp" {
		t.Fatalf("the finale never gives its ending away %+v", w)
	}
	ended := &ent.CreativeVersion{Copy: map[string]any{"script": map[string]any{"scenes": []any{
		map[string]any{"shot": "b_roll", "voiceover": "[tense] She ran. Who has the key?"},
		map[string]any{"shot": "end_card", "voiceover": "Order now."},
	}}}}
	if got := cliffhangerOf(ended); got != "Who has the key?" {
		t.Fatalf("cliffhanger %q", got)
	}
	s := storyCoverWords(CoverSeries, "Amina's Shop", ep, "Amina's shop is failing.", "")
	if len(s.Variants) != 2 || s.Variants[0] != "Amina's Shop" || s.Subline != "A story in 5 episodes" {
		t.Fatalf("series words dedupe the hook that repeats the premise: %+v", s)
	}
	if got := seriesTitleOf("Amina's Shop: episode 2 of 5"); got != "Amina's Shop" {
		t.Fatalf("series title %q", got)
	}
	p := coverPrompt(ep, true)
	for _, want := range []string{"drama", "Amina, the shop owner, woman in her 30s", "same people as in the reference"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt %q lacks %q", p, want)
		}
	}
}

func TestCoverStillsAreTheCastKeyArt(t *testing.T) {
	v := &ent.CreativeVersion{Metadata: map[string]any{"storyboard": map[string]any{"stills": []any{
		map[string]any{"source": "owner_photo", "url": "https://m/owner.jpg"},
		map[string]any{"source": "generated", "url": "https://m/s1-logo.jpg", "plain_url": "https://m/s1.jpg"},
		map[string]any{"source": "generated", "url": "https://m/s2.jpg"},
		map[string]any{"source": "generated", "url": "https://m/s3.jpg"},
		map[string]any{"source": "generated", "url": "https://m/s4.jpg"},
	}}}}
	got := coverStills([]*ent.CreativeVersion{{Metadata: map[string]any{}}, v})
	if len(got) != maxCoverStills || got[0] != "https://m/s1.jpg" || got[1] != "https://m/s2.jpg" {
		t.Fatalf("stills %v", got)
	}
	if coverStills(nil) != nil {
		t.Fatal("no storyboard, no stills")
	}
}

func TestOpenWithHookKeepsTagsAndTheRest(t *testing.T) {
	got := OpenWithHook("[warm] Meet our till. It never stops.", "Why did the till stop?")
	if got != "[warm] Why did the till stop? It never stops." {
		t.Fatalf("got %q", got)
	}
	if got := OpenWithHook("One line only", "New hook"); got != "New hook." {
		t.Fatalf("got %q", got)
	}
	if got := OpenWithHook("Keep me.", "  "); got != "Keep me." {
		t.Fatalf("an empty hook changes nothing: %q", got)
	}
}
