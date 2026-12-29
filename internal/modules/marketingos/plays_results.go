package marketingos

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// The verdict on a play (plays.go): the ads and posts that follow it against the business's other
// ads and posts on the same platform. A play is won or lost only on enough numbers; until then it
// runs on. Ads decide before posts, results before views.

// How much better or worse a play must do.
const (
	adWon, adLost     = 1.2, 0.7 // results for the same money, or viewers held
	postWon, postLost = 1.3, 0.6 // median views, or likes, comments and shares

	// minClicks and minPosts keep a rate of a handful from deciding.
	minClicks = 30
	minPosts  = 3
	// minPostViews and minPostActions are the least a median post must reach on the better side.
	minPostViews   = 100
	minPostActions = 5
)

// PlayEvidence is what the business's own work shows.
type PlayEvidence struct {
	Versions []learning.PlayVersion
	Ads      []learning.AdResult
	Posts    []learning.PostResult
	// MinResults is the fewest leads or messages an ad is judged on (service config
	// agents.learning.min_leads).
	MinResults int
}

// JudgePlays counts each open play's videos and posters and settles it when the numbers are clear.
// Only work made after the play was proposed counts, so a play that comes back starts afresh. A won
// play stays won until its own numbers say otherwise.
func JudgePlays(plays []Play, ev PlayEvidence, now time.Time) []Play {
	stamp := now.UTC().Format(time.RFC3339)
	out := slices.Clone(plays)
	for i := range out {
		p := &out[i]
		if !p.Open() {
			continue
		}
		since := parseTime(p.CreatedAt)
		mine := func(play string, made time.Time) bool { return play == p.ID && !made.Before(since) }
		p.Uses = 0
		for _, v := range ev.Versions {
			if mine(v.Play, v.CreatedAt) {
				p.Uses++
			}
		}
		if p.Uses == 0 {
			continue
		}
		if p.Status == PlayProposed {
			p.Status, p.StartedAt = PlayRunning, stamp
		}
		v := judgeAds(ev, mine)
		if v.status == "" {
			// The posts decide when the ads cannot; an open ad result still shows its numbers.
			if posts := judgePosts(ev, mine); posts.status != "" || v.results == "" {
				v = posts
			}
		}
		if v.results != "" {
			p.Results = v.results
		}
		if v.status != "" && v.status != p.Status {
			p.Status, p.Reason, p.ClosedAt = v.status, v.reason, ""
			if v.status == PlayLost {
				p.ClosedAt = stamp
			}
		}
	}
	return capPlays(out)
}

// verdict is a play's result: status "" is not clear yet.
type verdict struct{ status, reason, results string }

type mineFunc func(play string, made time.Time) bool

// judgeAds judges the platform the play got most views on first, then the others until one is clear.
func judgeAds(ev PlayEvidence, mine mineFunc) verdict {
	type sides struct{ ours, others []learning.CreativeInsights }
	by := map[string]*sides{}
	for _, a := range ev.Ads {
		s := by[a.Platform]
		if s == nil {
			s = &sides{}
			by[a.Platform] = s
		}
		if mine(a.Play, a.CreatedAt) {
			s.ours = append(s.ours, a.CreativeInsights)
		} else {
			s.others = append(s.others, a.CreativeInsights)
		}
	}
	type pair struct{ ours, others learning.CreativeInsights }
	var pairs []pair
	for _, platform := range sortedKeys(by) {
		if s := by[platform]; len(s.ours) > 0 {
			pairs = append(pairs, pair{learning.AddUp(s.ours), learning.AddUp(s.others)})
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].ours.Impressions > pairs[j].ours.Impressions })
	var first verdict
	for i, p := range pairs {
		v := compareAds(p.ours, p.others, ev.MinResults)
		if v.status != "" {
			return v
		}
		if i == 0 {
			first = v
		}
	}
	return first
}

// compareAds holds the play's ads against the business's other ads on one platform.
func compareAds(ours, others learning.CreativeInsights, minResults int) verdict {
	if ours.Impressions < learning.MinWinnerImpressions || others.Impressions < learning.MinWinnerImpressions {
		return verdict{}
	}
	need := int64(max(minResults, 1))
	if others.Results >= need && others.Spend > 0 && ours.Spend > 0 && ours.Currency == others.Currency {
		cost := others.Spend / float64(others.Results)
		expected := ours.Spend / cost // what the other ads bring for the same money
		share := float64(ours.Results) / expected
		theirs := learning.Money(others.Currency, cost)
		if ours.Results == 0 {
			v := verdict{results: fmt.Sprintf("No lead or message yet for %s. Our other ads pay %s for each.", learning.Money(ours.Currency, ours.Spend), theirs)}
			if expected >= float64(need) {
				v.status, v.reason = PlayLost, "It brought no lead or message for money that brings some with our other ads."
			}
			return v
		}
		what := "1 lead or message"
		if ours.Results > 1 {
			what = fmt.Sprintf("%d leads and messages", ours.Results)
		}
		v := verdict{results: fmt.Sprintf("%s for %s each. Our other ads pay %s.", what, learning.Money(ours.Currency, ours.Spend/float64(ours.Results)), theirs)}
		switch {
		case ours.Results >= need && share >= adWon:
			v.status, v.reason = PlayWon, "It brings more leads and messages for the same money than our other ads."
		case expected >= float64(need+2) && share <= adLost:
			v.status, v.reason = PlayLost, "It brings fewer leads and messages for the same money than our other ads."
		}
		return v
	}
	// Not enough leads to compare: how many viewers the opening held, or how many clicked.
	if ours.Views3s > 0 && others.Views3s > 0 {
		return byRate(ours.View3sRate, others.View3sRate, "of the viewers watched 3 seconds or more")
	}
	if ours.Clicks+others.Clicks >= minClicks && others.Clicks > 0 {
		return byRate(ours.CTR, others.CTR, "of the viewers clicked")
	}
	return verdict{}
}

func byRate(ours, others float64, what string) verdict {
	v := verdict{results: fmt.Sprintf("%s %s. With our other ads %s.", learning.Percent(ours), what, learning.Percent(others))}
	switch {
	case others <= 0:
	case ours/others >= adWon:
		v.status, v.reason = PlayWon, "It holds more viewers than our other ads."
	case ours/others <= adLost:
		v.status, v.reason = PlayLost, "It holds fewer viewers than our other ads."
	}
	return v
}

// judgePosts compares the median post that follows the play with the median other post on the same
// platform.
func judgePosts(ev PlayEvidence, mine mineFunc) verdict {
	type sides struct{ ours, others []learning.PostResult }
	by := map[string]*sides{}
	for _, r := range ev.Posts {
		s := by[r.Platform]
		if s == nil {
			s = &sides{}
			by[r.Platform] = s
		}
		if mine(r.Play, r.MadeAt) {
			s.ours = append(s.ours, r)
		} else {
			s.others = append(s.others, r)
		}
	}
	for _, platform := range sortedKeys(by) {
		s := by[platform]
		if len(s.ours) < minPosts || len(s.others) < minPosts {
			continue
		}
		// Views when the platform gives them, else likes, comments and shares.
		value, least, what := func(r learning.PostResult) float64 { return float64(r.Actions()) }, minPostActions, "likes, comments and shares"
		if hasViews(s.ours) && hasViews(s.others) {
			value, least, what = func(r learning.PostResult) float64 { return float64(r.Views) }, minPostViews, "views"
		}
		ours, others := median(s.ours, value), median(s.others, value)
		if math.Max(ours, others) < float64(least) {
			continue
		}
		v := verdict{results: fmt.Sprintf("A usual post gets %.0f %s. Our other posts get %.0f.", ours, what, others)}
		switch {
		case ours >= postWon*others:
			v.status, v.reason = PlayWon, "Its posts do better than our other posts."
		case ours <= postLost*others:
			v.status, v.reason = PlayLost, "Its posts do worse than our other posts."
		}
		return v
	}
	return verdict{}
}

func hasViews(list []learning.PostResult) bool {
	return !slices.ContainsFunc(list, func(r learning.PostResult) bool { return r.Views <= 0 })
}

func median(list []learning.PostResult, value func(learning.PostResult) float64) float64 {
	n := make([]float64, 0, len(list))
	for _, r := range list {
		n = append(n, value(r))
	}
	slices.Sort(n)
	mid := len(n) / 2
	if len(n)%2 == 1 {
		return n[mid]
	}
	return (n[mid-1] + n[mid]) / 2
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
