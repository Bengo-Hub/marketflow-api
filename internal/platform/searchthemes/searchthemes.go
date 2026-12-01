// Package searchthemes writes Performance Max search themes from a business's own words (owner,
// 2026-12-01, plan M2): Google takes up to 50 per asset group (support.google.com/google-ads/answer/
// 14767319, read 2026-12-01). Themes come from the offerings, each with the town, the country and
// "near me", the website's page titles, the business name and any extra lines (Google's field
// writer in marketflow-ai). A theme Google would refuse (google.ThemeOK) or one with a word its
// policies flag or that promises what an ad may not is left out.
package searchthemes

import (
	"strings"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Input is what the themes are written from.
type Input struct {
	Name        string
	Services    []string
	PageTitles  []string
	City        string
	CountryCode string
	Extra       []string
}

// countryNames are the countries MarketFlow serves.
var countryNames = map[string]string{"KE": "Kenya", "UG": "Uganda", "TZ": "Tanzania", "RW": "Rwanda", "ET": "Ethiopia",
	"NG": "Nigeria", "GH": "Ghana", "ZA": "South Africa", "US": "United States", "GB": "United Kingdom"}

// risky are words Google's policies flag in search themes or that promise what an ad may not
// (superlatives, guarantees, restricted trades).
var risky = map[string]bool{"best": true, "cheapest": true, "guaranteed": true, "guarantee": true, "cure": true,
	"free": true, "casino": true, "betting": true, "bet": true, "crypto": true, "loan": true, "loans": true, "weapon": true,
	"weapons": true, "cbd": true, "pharmacy": true, "#1": true}

// Safe reports a theme Google would take that names nothing risky.
func Safe(t string) bool {
	if !google.ThemeOK(t) {
		return false
	}
	for _, w := range strings.Fields(strings.ToLower(t)) {
		if risky[w] {
			return false
		}
	}
	return true
}

// Normal is a theme as compared and sent: lower case, single spaces, no edge punctuation.
func Normal(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.Trim(s, " .,!?:;\"")), " "))
}

// Candidates are the themes in order of preference.
func Candidates(in Input) []string {
	var out []string
	add := func(s string) {
		if s = Normal(s); s != "" {
			out = append(out, s)
		}
	}
	country := countryNames[strings.ToUpper(in.CountryCode)]
	for _, s := range in.Services {
		add(s)
	}
	for _, s := range in.Services {
		if in.City != "" {
			add(s + " " + in.City)
		}
		if country != "" {
			add(s + " " + country)
		}
		add(s + " near me")
	}
	for _, t := range in.PageTitles {
		add(t)
	}
	add(in.Name)
	for _, s := range in.Extra {
		add(s)
	}
	return out
}

// Pick is up to need candidates that are safe and not already held (held keys are Normal).
func Pick(cands []string, held map[string]bool, need int) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range cands {
		if len(out) >= need {
			break
		}
		if held[t] || seen[t] || !Safe(t) {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}
