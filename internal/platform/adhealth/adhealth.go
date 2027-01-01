// Package adhealth reads a running campaign's daily results for the problems no platform status
// names: a creative people tire of, a learning phase that never ends, clicks that never become
// results, and a campaign that quietly stopped showing. It is platform neutral, so Google, Meta
// and TikTok campaigns are judged by one rule set; each platform's own status codes stay with
// its source.
package adhealth

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// LearningEvents is the number of results the learning phase looks for in a week (Meta: about
// 50 optimisation events in 7 days; TikTok: 50 conversions; both read 2026-11-29).
const LearningEvents = 50

// LearningDaily is the daily budget that reaches LearningEvents results in 7 days at a cost per
// result, rounded up; 0 when the cost is unknown.
func LearningDaily(costPerResult float64) float64 {
	if costPerResult <= 0 {
		return 0
	}
	return math.Ceil(costPerResult * LearningEvents / 7)
}

// SafeBudgetStep is the largest daily budget change, up or down, that Meta and TikTok take
// without a fresh learning phase (both advise changes of about 20% at most).
const SafeBudgetStep = 0.20

// BudgetStepNote warns that a daily budget change bigger than SafeBudgetStep may restart
// learning on a platform that has a learning phase; "" when the change is within it.
func BudgetStepNote(platform string, learns bool, from, to float64) string {
	if !learns || from <= 0 || to <= 0 {
		return ""
	}
	change := math.Abs(to-from) / from
	if change <= SafeBudgetStep+1e-9 {
		return ""
	}
	return fmt.Sprintf("This changes the daily budget by %s. %s may start learning again after a change of more than about 20%%; steps of up to 20%% a few days apart keep what it learned.",
		strconv.FormatFloat(math.Round(change*100), 'f', 0, 64)+"%", platform)
}

// SettingKey is the svcconfig object that tunes the thresholds (platform row, a tenant's own
// fields win): fatigue_drop, min_impressions, no_result_clicks, quiet_days, max_frequency.
const SettingKey = "ads.health"

// Thresholds say when a pattern counts.
type Thresholds struct {
	// FatigueDrop is the fall in click rate, week on week, that reads as creative fatigue.
	FatigueDrop float64
	// MinImpressions is what each week needs before its click rate means anything.
	MinImpressions int64
	// NoResultClicks is how many clicks with no result at all is worth a look.
	NoResultClicks int64
	// QuietDays is how many full days with no impressions count as stopped.
	QuietDays int
	// MaxFrequency is the average views per person in 7 days past which the same people see the
	// ad too often (platforms that report reach).
	MaxFrequency float64
	// MinAdsPerSet is the fewest running ads a running ad set should have, so the platform has
	// creatives to rotate and compare (platforms that report ads per ad set).
	MinAdsPerSet int
}

// Defaults: a 30% fall in click rate on at least 1,000 impressions a week, 50 clicks with no
// result, three quiet days, about three views per person a week, and at least two ads per ad set.
var Defaults = Thresholds{FatigueDrop: 0.30, MinImpressions: 1000, NoResultClicks: 50, QuietDays: 3, MaxFrequency: 3, MinAdsPerSet: 2}

// ThresholdsFrom lays a settings object over the defaults; a missing or out-of-range field keeps
// its default.
func ThresholdsFrom(m map[string]any) Thresholds {
	t := Defaults
	if v, ok := num(m["fatigue_drop"]); ok && v > 0 && v < 1 {
		t.FatigueDrop = v
	}
	if v, ok := num(m["min_impressions"]); ok && v >= 100 {
		t.MinImpressions = int64(v)
	}
	if v, ok := num(m["no_result_clicks"]); ok && v >= 10 {
		t.NoResultClicks = int64(v)
	}
	if v, ok := num(m["quiet_days"]); ok && v >= 1 && v <= 14 {
		t.QuietDays = int(v)
	}
	if v, ok := num(m["max_frequency"]); ok && v >= 1.5 && v <= 10 {
		t.MaxFrequency = v
	}
	// 0 turns the check off; above 6 it would ask for more ads than anyone keeps running.
	if v, ok := num(m["min_ads_per_set"]); ok && v >= 0 && v <= 6 {
		t.MinAdsPerSet = int(v)
	}
	return t
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

// Day is one day's results.
type Day struct {
	Date        string // YYYY-MM-DD
	Impressions int64
	Clicks      int64
	Results     float64
	Spend       float64
}

// Severity of a finding: limiting (it runs less well than it could) or info.
const (
	Limiting = "limiting"
	Info     = "info"
)

// Codes of the findings.
const (
	CodeFatigue   = "CREATIVE_FATIGUE"
	CodeLearning  = "LEARNING_LIMITED"
	CodeNoResults = "CLICKS_NO_RESULTS"
	CodeQuiet     = "STOPPED_SHOWING"
	CodeFrequency = "HIGH_FREQUENCY"
	CodeFewAds    = "FEW_ADS_IN_AD_SET"
)

// AdSet is one running ad set's running ads. Mixed marks an ad that already mixes several
// creatives (Meta's dynamic creative or flexible format), which gives the platform a choice alone.
type AdSet struct {
	Ads   int
	Mixed bool
}

// Finding is one problem, in plain words, with what to do.
type Finding struct {
	Code     string
	Severity string
	Title    string
	Fix      string
}

// Input is one campaign.
type Input struct {
	Platform string // its display name: Google Ads, Meta, TikTok
	Currency string
	Active   bool // on and expected to serve
	// Learns is true for platforms whose delivery has a learning phase sized in results a week
	// (Meta, TikTok); Google reports its own learning status.
	Learns bool
	// Explained is true when the platform's own status already says why it does not serve, so
	// the stopped-showing check would only repeat it.
	Explained bool
	// Results reach the platform through MarketFlow (Meta Conversions API, TikTok pixel, Google
	// offline conversions): named in the no-results fix.
	ResultsVia string
	Days       []Day
	// Frequency is the average views per person over the last 7 full days, 0 when the platform
	// does not report reach.
	Frequency float64
	// AdSets are the running ad sets with their running ads, nil when the platform's ads were
	// not read.
	AdSets []AdSet
	// From is the first day of the window read; platforms leave days without impressions out
	// of their reports, so every day from here to yesterday counts, empty or not. Zero means the
	// earliest day given.
	From time.Time
	Now  time.Time
}

// Check returns the findings for one campaign, most serious first.
func Check(in Input, t Thresholds) []Finding {
	days := fullDays(in.Days, in.From, in.Now)
	if len(days) == 0 {
		return nil
	}
	var out []Finding
	if f, ok := quiet(in, days, t); ok {
		out = append(out, f)
	}
	if f, ok := fatigue(in, days, t); ok {
		out = append(out, f)
	}
	if f, ok := frequency(in, t); ok {
		out = append(out, f)
	}
	if f, ok := fewAds(in, t); ok {
		out = append(out, f)
	}
	if f, ok := noResults(in, days, t); ok {
		out = append(out, f)
	}
	if f, ok := learning(in, days); ok {
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Severity == Limiting && out[j].Severity != Limiting })
	return out
}

// fullDays is one row per calendar day from the window's start to yesterday, in order: a day
// the report left out is an empty day, and today's row, still filling in, is dropped.
func fullDays(ds []Day, from, now time.Time) []Day {
	const layout = "2006-01-02"
	today := now.UTC().Format(layout)
	byDate := map[string]Day{}
	first := ""
	for _, d := range ds {
		if d.Date == "" || d.Date >= today {
			continue
		}
		e := byDate[d.Date]
		e.Date = d.Date
		e.Impressions += d.Impressions
		e.Clicks += d.Clicks
		e.Results += d.Results
		e.Spend += d.Spend
		byDate[d.Date] = e
		if first == "" || d.Date < first {
			first = d.Date
		}
	}
	if !from.IsZero() {
		first = from.UTC().Format(layout)
	}
	start, err := time.Parse(layout, first)
	if err != nil {
		return nil
	}
	end, _ := time.Parse(layout, today)
	var out []Day
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		k := d.Format(layout)
		row := byDate[k]
		row.Date = k
		out = append(out, row)
	}
	return out
}

func sum(ds []Day) (imp, clk int64, res, spend float64) {
	for _, d := range ds {
		imp += d.Impressions
		clk += d.Clicks
		res += d.Results
		spend += d.Spend
	}
	return
}

func quiet(in Input, days []Day, t Thresholds) (Finding, bool) {
	if !in.Active || in.Explained || len(days) <= t.QuietDays {
		return Finding{}, false
	}
	recent, before := days[len(days)-t.QuietDays:], days[:len(days)-t.QuietDays]
	ri, _, _, _ := sum(recent)
	bi, _, _, _ := sum(before)
	if ri > 0 || bi == 0 {
		return Finding{}, false
	}
	return Finding{Code: CodeQuiet, Severity: Limiting, Title: "It stopped showing",
		Fix: fmt.Sprintf("No one saw it in the last %d days although it is on. In %s check the payment method and balance, and whether an ad was rejected.", t.QuietDays, in.Platform)}, true
}

func fatigue(in Input, days []Day, t Thresholds) (Finding, bool) {
	if len(days) < 14 {
		return Finding{}, false
	}
	thisWeek, lastWeek := days[len(days)-7:], days[len(days)-14:len(days)-7]
	ti, tc, _, _ := sum(thisWeek)
	li, lc, _, _ := sum(lastWeek)
	if ti < t.MinImpressions || li < t.MinImpressions || lc == 0 {
		return Finding{}, false
	}
	now, was := float64(tc)/float64(ti), float64(lc)/float64(li)
	if 1-now/was < t.FatigueDrop {
		return Finding{}, false
	}
	return Finding{Code: CodeFatigue, Severity: Limiting, Title: "People click less than they did",
		Fix: fmt.Sprintf("The click rate fell from %s to %s this week, so the creative is tiring. Add a new video or picture to the campaign from the Studio instead of editing the running ad, so it keeps what it learned. %s favours several different creatives over one.",
			pct(was), pct(now), in.Platform)}, true
}

func frequency(in Input, t Thresholds) (Finding, bool) {
	if !in.Active || t.MaxFrequency <= 0 || in.Frequency < t.MaxFrequency {
		return Finding{}, false
	}
	return Finding{Code: CodeFrequency, Severity: Limiting, Title: "The same people see it too often",
		Fix: fmt.Sprintf("Each person saw it about %s times in the last 7 days. Past about %s a week people start scrolling past it and each result costs more. Add a new video or picture from the Studio, or widen the audience, so it reaches new people.",
			trim(in.Frequency), trim(t.MaxFrequency))}, true
}

// fewAds flags running ad sets with fewer running ads than MinAdsPerSet. With one ad the platform
// has nothing to rotate or compare: that ad tires sooner and nothing shows which message works.
// Meta and TikTok both advise several creatives in each ad set or ad group.
func fewAds(in Input, t Thresholds) (Finding, bool) {
	if !in.Active || t.MinAdsPerSet < 2 {
		return Finding{}, false
	}
	short := 0
	for _, s := range in.AdSets {
		if s.Ads > 0 && s.Ads < t.MinAdsPerSet && !s.Mixed {
			short++
		}
	}
	if short == 0 {
		return Finding{}, false
	}
	sets := "One ad set has"
	if short > 1 {
		sets = fmt.Sprintf("%d ad sets have", short)
	}
	// A tip: an ad set with one ad runs fully (owner, 2027-01-01, on a boost that ran well).
	return Finding{Code: CodeFewAds, Severity: Info, Title: "More ads would show which one works best",
		Fix: fmt.Sprintf("%s fewer than %d ads running, so %s has nothing to rotate and the ad tires sooner. Add 2 or 3 more from the Studio to the same ad set, each with a different opening, picture or offer, and %s will show the one that works best.",
			sets, t.MinAdsPerSet, in.Platform, in.Platform)}, true
}

func noResults(in Input, days []Day, t Thresholds) (Finding, bool) {
	_, clk, res, _ := sum(days)
	if clk < t.NoResultClicks || res > 0 {
		return Finding{}, false
	}
	via := ""
	if in.ResultsVia != "" {
		via = " MarketFlow sends " + in.Platform + " its leads through " + in.ResultsVia + ", so check that is connected in Settings, Ads setup."
	}
	return Finding{Code: CodeNoResults, Severity: Limiting, Title: "Clicks but no results",
		Fix: fmt.Sprintf("%d people clicked but none became a result. Open the ad's page on a phone and check it loads fast and its form sends.%s", clk, via)}, true
}

func learning(in Input, days []Day) (Finding, bool) {
	if !in.Learns || !in.Active {
		return Finding{}, false
	}
	served := 0
	for _, d := range days {
		if d.Impressions > 0 {
			served++
		}
	}
	if served < 7 || len(days) < 7 {
		return Finding{}, false
	}
	_, _, week, _ := sum(days[len(days)-7:])
	if week >= LearningEvents {
		return Finding{}, false
	}
	fix := fmt.Sprintf("%s got %s results in the last 7 days and looks for about %d a week to finish learning, so it still shows the ad to people it is unsure of.",
		in.Platform, trim(week), LearningEvents)
	if _, _, res, spend := sum(days); res > 0 && spend > 0 {
		cpr := spend / res
		fix += fmt.Sprintf(" At your cost per result of about %s that needs about %s a day.", money(cpr, in.Currency), money(LearningDaily(cpr), in.Currency))
	} else {
		fix += " A goal closer to the click, such as a lead form instead of a sale, gets there sooner."
	}
	fix += " Change the budget by no more than 20% at a time, so learning does not start again."
	return Finding{Code: CodeLearning, Severity: Info, Title: "Still learning: too few results a week", Fix: fix}, true
}

func pct(f float64) string { return strconv.FormatFloat(f*100, 'f', 1, 64) + "%" }

func trim(f float64) string { return strconv.FormatFloat(math.Round(f*10)/10, 'f', -1, 64) }

func money(v float64, cur string) string {
	s := strconv.FormatInt(int64(math.Ceil(v)), 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if cur == "" {
		return s
	}
	return cur + " " + s
}
