package creative

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func storyInput() StorySeriesInput {
	return StorySeriesInput{Title: "Mama Achieng's shop", Offering: map[string]any{"name": "POS System"}, Episodes: 3,
		StartAt: time.Now().Add(48 * time.Hour), IntervalDays: 1, CTA: "Book a demo on WhatsApp",
		Bible: StoryBible{Premise: "A Kisumu shop owner loses sales every time the internet drops", Genre: "Drama",
			Cast: []StoryCast{{Name: "Achieng", Role: "the shop owner", Look: "Kenyan woman in her forties, kitenge apron", Voice: "female"}}},
		Beats: []string{"The internet drops in the December rush"}}
}

// A story series is the teaser planner with kind "story": episodes then a finale, the bible on
// every episode, "next episode" lines, and the writer's series map carries the story.
func TestStorySeriesPlan(t *testing.T) {
	in := storyInput()
	if err := in.validate(time.Now()); err != nil {
		t.Fatal(err)
	}
	parts := in.plan("s1", time.UTC)
	if len(parts) != 3 || parts[0].Stage != StoryEpisodeStage || parts[2].Stage != StoryFinaleStage || parts[2].Next != "" ||
		!strings.HasPrefix(parts[0].Next, "Episode 2 on ") || parts[0].Clue != "The internet drops in the December rush" ||
		parts[1].Story == nil || parts[1].Story.Cast[0].Name != "Achieng" || parts[1].Story.Genre != "drama" {
		t.Fatalf("parts = %+v", parts)
	}
	meta := map[string]any{MetaSeries: parts[0]}
	got := SeriesOf(meta)
	if got == nil || got.Kind != SeriesKindStory || got.Stage != StoryEpisodeStage || SeriesClue(meta) {
		t.Fatalf("read back = %+v", got)
	}
	if m := seriesScript(got); m["kind"] != SeriesKindStory || m["story"] == nil {
		t.Fatalf("writer map = %v", m)
	}
	var v VideoAdInput
	seriesVideoDefaults(&v, got)
	if v.Format != "1080x1920" || v.Seconds != 30 || v.Approach != "story-episode" || v.CTA != "Follow for the next episode" {
		t.Fatalf("video defaults = %+v", v)
	}
	for name, mut := range map[string]func(*StorySeriesInput){
		"no premise": func(i *StorySeriesInput) { i.Bible.Premise = "" },
		"no cast":    func(i *StorySeriesInput) { i.Bible.Cast = nil },
		"bad voice":  func(i *StorySeriesInput) { i.Bible.Cast[0].Voice = "robot" },
		"too many":   func(i *StorySeriesInput) { i.Episodes = 9 },
	} {
		bad := storyInput()
		mut(&bad)
		if err := bad.validate(time.Now()); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The episodes are made in order, the finale asks for leads, and they count toward the month.
func TestCreateStorySeries(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := newTenant(t, db)
	s := NewService(db, zap.NewNop())
	briefs, err := s.CreateStorySeries(ctx, tid, nil, storyInput())
	if err != nil || len(briefs) != 3 || !strings.Contains(briefs[2].Title, "finale") || briefs[2].Objective != "leads" {
		t.Fatalf("series: %v %v", briefs, err)
	}
	if n, err := s.StoryEpisodesUsed(ctx, tid); err != nil || n != 3 {
		t.Fatalf("episodes used = %d %v", n, err)
	}
}

// The episode limit is a 402 usage limit naming story_episodes_monthly.
func TestStoryLimitError(t *testing.T) {
	err := error(&StoryLimitError{Limit: 8, Used: 6, Asked: 4})
	if !errors.Is(err, ErrRemixLimit) || !strings.Contains(err.Error(), "8 story episodes a month") {
		t.Fatalf("limit error: %v", err)
	}
}
