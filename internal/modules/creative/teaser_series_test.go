package creative

import (
	"strings"
	"testing"
	"time"
)

func TestTeaserSeriesPlan(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	in := TeaserSeriesInput{Title: "Hadia launch", Offering: map[string]any{"name": "Hadia"}, StartAt: now.Add(48 * time.Hour), Launch: "12 December"}
	if err := in.validate(now); err != nil {
		t.Fatal(err)
	}
	parts := in.plan("s1", time.UTC)
	if len(parts) != 4 || parts[3].Stage != SeriesRevealStage || parts[0].Stage != SeriesClueStage {
		t.Fatalf("%+v", parts)
	}
	if parts[0].Next != "Clue 2 on Sat 5 Dec" || parts[2].Next != "The reveal on Wed 9 Dec" || parts[3].Next != "" {
		t.Fatalf("next lines %q %q %q", parts[0].Next, parts[2].Next, parts[3].Next)
	}
	if !strings.Contains(parts[0].Clue, "question mark") || parts[1].PublishAt != "2026-12-05T09:00:00Z" {
		t.Fatalf("clue %q at %s", parts[0].Clue, parts[1].PublishAt)
	}
	if partTitle("Hadia launch", parts[1]) != "Hadia launch: clue 2 of 3" || partTitle("Hadia launch", parts[3]) != "Hadia launch: the reveal" {
		t.Fatal("titles")
	}
	for _, bad := range []TeaserSeriesInput{
		{Title: "x", Offering: map[string]any{"name": "y"}, Parts: 6},
		{Title: "x"},
		{Title: "x", Offering: map[string]any{"name": "y"}, WaitlistURL: "http://a"},
	} {
		if bad.validate(now) == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestSeriesVideoDefaultsHideTheProduct(t *testing.T) {
	clue := &SeriesPart{Index: 1, Total: 4, Stage: SeriesClueStage, Next: "Clue 2 on Fri 4 Dec", Teaser: "Something is coming"}
	in := VideoAdInput{Seconds: 30}
	seriesVideoDefaults(&in, clue)
	if in.Seconds != 10 || in.Format != "1080x1920" || in.Approach != "teaser-clue" || in.Headline != "Something is coming" || in.Subline != clue.Next {
		t.Fatalf("%+v", in)
	}
	rev := VideoAdInput{Seconds: 12}
	seriesVideoDefaults(&rev, &SeriesPart{Stage: SeriesRevealStage, Tagline: "The gift registry made for Kenya", CTA: "Join the waitlist"})
	if rev.Seconds != 12 || rev.Approach != "teaser-reveal" || rev.Subline != "The gift registry made for Kenya" || rev.CTA != "Join the waitlist" {
		t.Fatalf("%+v", rev)
	}
	if SeriesOf(map[string]any{MetaSeries: map[string]any{"index": 2, "total": 4, "stage": "clue"}}) == nil || !SeriesClue(map[string]any{MetaSeries: map[string]any{"index": 2, "total": 4}}) {
		t.Fatal("series read")
	}
	if SeriesOf(map[string]any{}) != nil || SeriesOf(map[string]any{MetaSeries: map[string]any{"index": 5, "total": 4}}) != nil {
		t.Fatal("bad series read")
	}
}

func TestSeriesWordsAndPlaylistName(t *testing.T) {
	if got := seriesWords("What is under the cloth?", &SeriesPart{Stage: SeriesClueStage, Next: "Clue 2 on Fri"}); got != "What is under the cloth?\nClue 2 on Fri" {
		t.Fatalf("%q", got)
	}
	got := seriesWords("Meet Hadia", &SeriesPart{Stage: SeriesRevealStage, Launch: "12 December", Waitlist: "https://hadia.example/w"})
	if !strings.Contains(got, "Launching 12 December") || !strings.Contains(got, "Join the waitlist: https://hadia.example/w") {
		t.Fatalf("%q", got)
	}
}

func TestJoinAudiences(t *testing.T) {
	in := BriefInput{Audiences: []string{" Brides to be ", "brides to be", "Corporate; HR", ""}}
	if err := in.joinAudiences(); err != nil {
		t.Fatal(err)
	}
	if *in.Audience != "Brides to be; Corporate, HR" || len(in.Metadata["audiences"].([]any)) != 2 || !in.mergeMetadata {
		t.Fatalf("%q %v", *in.Audience, in.Metadata)
	}
	many := BriefInput{Audiences: []string{"a", "b", "c", "d", "e", "f"}}
	if many.joinAudiences() == nil {
		t.Fatal("six audiences accepted")
	}
	none := BriefInput{}
	if none.joinAudiences() != nil || none.Audience != nil {
		t.Fatal("no audiences list leaves the audience alone")
	}
}
