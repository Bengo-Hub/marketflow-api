package adsetup

import (
	"strings"
	"testing"
	"time"
)

func TestScoreSeriesIsBoundedAndTrendReads(t *testing.T) {
	var list []ScorePoint
	day := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 200; i++ {
		list = addPoint(list, day.AddDate(0, 0, i).Format(time.DateOnly), 0.5+float64(i)/1000)
	}
	list = addPoint(list, day.AddDate(0, 0, 199).Format(time.DateOnly), 0.97444) // the same day again replaces it
	if len(list) != scoreDays || list[len(list)-1].Score != 0.9744 {
		t.Fatalf("%d points, last %+v", len(list), list[len(list)-1])
	}
	tr, ok := TrendOf(list)
	if !ok || tr.WeekAgo == nil || tr.MonthAgo == nil || *tr.WeekAgo != 0.692 {
		t.Fatalf("%+v", tr)
	}
	w := AdsWeek{Score: &tr}
	if s := w.ScoreLine(); !strings.HasPrefix(s, "Google's optimisation score: 97.4% (up 28.2 points on the week") {
		t.Fatal(s)
	}
	if _, ok := TrendOf(nil); ok {
		t.Fatal("trend of nothing")
	}
}

func TestWeekLinesListWaitingWithImpact(t *testing.T) {
	w := AdsWeek{Applied: []Change{{Title: "Applied: add Google's suggested sitelinks"}},
		Waiting: []Change{{Title: "Raise a budget that limits the campaign", CampaignName: "Software", Spend: true,
			Impact: &Impact{Currency: "USD", CurrentBudget: 8, RecommendedBudget: 15}}}}
	got := strings.Join(w.Lines("https://app/x/campaigns"), "\n")
	for _, want := range []string{"Applied this week: 1 change,", "- Applied: add Google's suggested sitelinks",
		"- Raise a budget that limits the campaign (Software), changes spend: Daily budget USD 8.00 to USD 15.00", "https://app/x/campaigns"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if (AdsWeek{}).Lines("x") != nil {
		t.Fatal("an empty week has lines")
	}
}
