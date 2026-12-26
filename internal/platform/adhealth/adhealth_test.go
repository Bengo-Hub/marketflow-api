package adhealth

import (
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

// series makes n full days ending yesterday, with today's partial row on the end.
func series(n int, f func(i int) Day) []Day {
	out := make([]Day, 0, n+1)
	for i := 0; i < n; i++ {
		d := f(i)
		d.Date = now.AddDate(0, 0, i-n).Format("2006-01-02")
		out = append(out, d)
	}
	return append(out, Day{Date: now.Format("2006-01-02")})
}

func codes(fs []Finding) []string {
	out := []string{}
	for _, f := range fs {
		out = append(out, f.Code)
	}
	return out
}

func has(fs []Finding, code string) (Finding, bool) {
	for _, f := range fs {
		if f.Code == code {
			return f, true
		}
	}
	return Finding{}, false
}

func TestFatigue(t *testing.T) {
	days := series(14, func(i int) Day {
		if i < 7 {
			return Day{Impressions: 500, Clicks: 10, Results: 8, Spend: 10}
		}
		return Day{Impressions: 500, Clicks: 5, Results: 8, Spend: 10}
	})
	f, ok := has(Check(Input{Platform: "Meta", Active: true, Days: days, Now: now}, Defaults), CodeFatigue)
	if !ok {
		t.Fatal("a halved click rate is fatigue")
	}
	if !strings.Contains(f.Fix, "2.0% to 1.0%") {
		t.Fatalf("fix names the rates: %q", f.Fix)
	}
	// A 20% fall is within the default 30%.
	mild := series(14, func(i int) Day {
		if i < 7 {
			return Day{Impressions: 500, Clicks: 10, Results: 8}
		}
		return Day{Impressions: 500, Clicks: 8, Results: 8}
	})
	if _, ok := has(Check(Input{Platform: "Meta", Active: true, Days: mild, Now: now}, Defaults), CodeFatigue); ok {
		t.Fatal("a 20% fall is not fatigue")
	}
	// Too few impressions to judge.
	small := series(14, func(i int) Day {
		if i < 7 {
			return Day{Impressions: 100, Clicks: 10, Results: 1}
		}
		return Day{Impressions: 100, Clicks: 1, Results: 1}
	})
	if _, ok := has(Check(Input{Platform: "Meta", Active: true, Days: small, Now: now}, Defaults), CodeFatigue); ok {
		t.Fatal("700 impressions a week is too few to judge")
	}
}

func TestLearning(t *testing.T) {
	days := series(10, func(int) Day { return Day{Impressions: 800, Clicks: 20, Results: 2, Spend: 600} })
	in := Input{Platform: "TikTok", Currency: "KES", Active: true, Learns: true, Days: days, Now: now}
	f, ok := has(Check(in, Defaults), CodeLearning)
	if !ok {
		t.Fatal("14 results a week is still learning")
	}
	// Cost per result 300, so 50 a week is 300*50/7 = 2,143 a day.
	if !strings.Contains(f.Fix, "KES 300") || !strings.Contains(f.Fix, "KES 2,143 a day") || !strings.Contains(f.Fix, "20%") {
		t.Fatalf("fix sizes the budget: %q", f.Fix)
	}
	if f.Severity != Info {
		t.Fatal("learning is advice, not a fault")
	}
	in.Learns = false
	if _, ok := has(Check(in, Defaults), CodeLearning); ok {
		t.Fatal("Google reports its own learning")
	}
	in.Learns = true
	in.Days = series(5, func(int) Day { return Day{Impressions: 800, Clicks: 20, Results: 2, Spend: 600} })
	if _, ok := has(Check(in, Defaults), CodeLearning); ok {
		t.Fatal("under 7 days it is normal learning")
	}
	in.Days = series(10, func(int) Day { return Day{Impressions: 800, Clicks: 20, Results: 8, Spend: 600} })
	if _, ok := has(Check(in, Defaults), CodeLearning); ok {
		t.Fatal("56 results a week has learned")
	}
}

func TestNoResultsAndQuiet(t *testing.T) {
	days := series(6, func(i int) Day {
		if i >= 3 {
			return Day{}
		}
		return Day{Impressions: 900, Clicks: 30, Spend: 400}
	})
	in := Input{Platform: "TikTok", Active: true, ResultsVia: "its pixel", Days: days, Now: now}
	got := Check(in, Defaults)
	f, ok := has(got, CodeNoResults)
	if !ok || !strings.Contains(f.Fix, "90 people clicked") || !strings.Contains(f.Fix, "its pixel") {
		t.Fatalf("clicks without results: %+v", got)
	}
	if _, ok := has(got, CodeQuiet); !ok {
		t.Fatalf("three empty days after serving is stopped: %v", codes(got))
	}
	// The platform's own status already says why.
	in.Explained = true
	if _, ok := has(Check(in, Defaults), CodeQuiet); ok {
		t.Fatal("an explained stop is not repeated")
	}
	// A paused campaign is quiet by choice.
	in.Explained, in.Active = false, false
	if _, ok := has(Check(in, Defaults), CodeQuiet); ok {
		t.Fatal("a paused campaign is quiet by choice")
	}
	// Today's empty partial row alone is not a stop.
	in.Active = true
	in.Days = series(5, func(int) Day { return Day{Impressions: 900, Clicks: 3, Results: 1} })
	if len(Check(in, Defaults)) != 0 {
		t.Fatalf("a healthy campaign has no findings: %v", codes(Check(in, Defaults)))
	}
}

func TestDaysLeftOutOfTheReportCount(t *testing.T) {
	// Served on the first three of six days; the report has no rows for the last three.
	from := now.AddDate(0, 0, -6)
	var days []Day
	for i := 0; i < 3; i++ {
		days = append(days, Day{Date: from.AddDate(0, 0, i).Format("2006-01-02"), Impressions: 900, Clicks: 3, Results: 1})
	}
	in := Input{Platform: "Meta", Active: true, Days: days, From: from, Now: now}
	if _, ok := has(Check(in, Defaults), CodeQuiet); !ok {
		t.Fatalf("missing days are empty days: %v", codes(Check(in, Defaults)))
	}
	if got := fullDays(days, from, now); len(got) != 6 || got[5].Impressions != 0 {
		t.Fatalf("six calendar days to yesterday, got %+v", got)
	}
}

func TestThresholdsFrom(t *testing.T) {
	got := ThresholdsFrom(map[string]any{"fatigue_drop": 0.5, "min_impressions": "2000", "no_result_clicks": 5.0, "quiet_days": 30.0})
	if got.FatigueDrop != 0.5 || got.MinImpressions != 2000 {
		t.Fatalf("valid fields apply: %+v", got)
	}
	if got.NoResultClicks != Defaults.NoResultClicks || got.QuietDays != Defaults.QuietDays {
		t.Fatalf("out-of-range fields keep the default: %+v", got)
	}
	if ThresholdsFrom(nil) != Defaults {
		t.Fatal("no setting is the defaults")
	}
}

func TestFrequency(t *testing.T) {
	days := series(5, func(int) Day { return Day{Impressions: 900, Clicks: 9, Results: 1} })
	in := Input{Platform: "Meta", Active: true, Days: days, Now: now, Frequency: 3.4}
	if f, ok := has(Check(in, Defaults), CodeFrequency); !ok || !strings.Contains(f.Fix, "about 3.4 times") {
		t.Fatalf("3.4 a week is too often: %+v", Check(in, Defaults))
	}
	in.Frequency = 2.1
	if _, ok := has(Check(in, Defaults), CodeFrequency); ok {
		t.Fatal("2.1 a week is fine")
	}
	in.Frequency, in.Active = 5, false
	if _, ok := has(Check(in, Defaults), CodeFrequency); ok {
		t.Fatal("a paused campaign is not judged")
	}
	if ThresholdsFrom(map[string]any{"max_frequency": 4.5}).MaxFrequency != 4.5 || ThresholdsFrom(map[string]any{"max_frequency": 0.5}).MaxFrequency != 3 {
		t.Fatal("max_frequency setting within 1.5 to 10")
	}
}

// A running ad set with a single ad gives the platform nothing to rotate; one that mixes several
// creatives in one ad (dynamic creative, flexible format) does not count as short.
func TestFewAds(t *testing.T) {
	days := series(5, func(int) Day { return Day{Impressions: 900, Clicks: 9, Results: 1} })
	in := Input{Platform: "Meta", Active: true, Days: days, Now: now, AdSets: []AdSet{{Ads: 1}, {Ads: 1}, {Ads: 3}}}
	f, ok := has(Check(in, Defaults), CodeFewAds)
	if !ok || !strings.HasPrefix(f.Fix, "2 ad sets have fewer than 2 ads") || f.Severity != Limiting {
		t.Fatalf("two single-ad sets: %+v", Check(in, Defaults))
	}
	in.AdSets = []AdSet{{Ads: 1, Mixed: true}, {Ads: 2}}
	if _, ok := has(Check(in, Defaults), CodeFewAds); ok {
		t.Fatal("a dynamic creative ad and a two-ad set are enough")
	}
	in.AdSets = nil
	if _, ok := has(Check(in, Defaults), CodeFewAds); ok {
		t.Fatal("ads that were not read are not judged")
	}
	in.AdSets, in.Active = []AdSet{{Ads: 1}}, false
	if _, ok := has(Check(in, Defaults), CodeFewAds); ok {
		t.Fatal("a paused campaign is not judged")
	}
	in.Active = true
	if f, ok := has(Check(in, ThresholdsFrom(map[string]any{"min_ads_per_set": 3})), CodeFewAds); !ok || !strings.HasPrefix(f.Fix, "One ad set has fewer than 3") {
		t.Fatalf("min_ads_per_set 3: %+v", f)
	}
	if _, ok := has(Check(in, ThresholdsFrom(map[string]any{"min_ads_per_set": 0})), CodeFewAds); ok {
		t.Fatal("min_ads_per_set 0 turns the check off")
	}
	if ThresholdsFrom(map[string]any{"min_ads_per_set": 9}).MinAdsPerSet != 2 {
		t.Fatal("min_ads_per_set above 6 keeps the default")
	}
}

func TestBudgetStepNote(t *testing.T) {
	if n := BudgetStepNote("Meta", true, 1000, 1500); !strings.Contains(n, "by 50%") || !strings.Contains(n, "Meta may start learning") {
		t.Fatalf("a 50%% raise warns: %q", n)
	}
	if n := BudgetStepNote("TikTok", true, 1000, 700); !strings.Contains(n, "by 30%") {
		t.Fatalf("a 30%% cut warns too: %q", n)
	}
	if BudgetStepNote("Meta", true, 1000, 1200) != "" {
		t.Fatal("20% is within the step")
	}
	if BudgetStepNote("Google Ads", false, 1000, 3000) != "" {
		t.Fatal("no note where there is no learning phase")
	}
	if BudgetStepNote("Meta", true, 0, 500) != "" {
		t.Fatal("no note for a first budget")
	}
}

func TestLearningDaily(t *testing.T) {
	if LearningDaily(0) != 0 || LearningDaily(70) != 500 {
		t.Fatalf("70 a result is 500 a day, got %v", LearningDaily(70))
	}
}
