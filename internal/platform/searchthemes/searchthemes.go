// Package searchthemes writes Performance Max search themes (Google takes up to 50 per asset
// group: support.google.com/google-ads/answer/14767319, read 2026-12-01) from the phrases buyers
// really search, not from the business's own product names (owner, 2026-12-01). For each offering
// the themes come, in this order, from:
//   - the terms set for it in service config (ads.search_themes.vocab, platform row and tenant
//     override), so a service can be pinned to its market's words (TruLoad: weighing software and
//     axle load management; an accounting product: accounting software, never "books");
//   - the field writer's themes (marketflow-ai, from the offering's description, the knowledge
//     base and the market signals);
//   - Keyword Planner's ideas around those, kept only when they share a word with the offering and
//     ranked by Google's real monthly searches in the country (the market research).
//
// A brand-only name ("TruLoad", "Books") is never a theme on its own: a name is used only when its
// words also describe the offering. Every theme passes the offering's and the tenant's avoid words,
// Google's own checks (google.ThemeOK) and the risky-word list.
package searchthemes

import (
	"sort"
	"strings"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Offer is one offering and what its themes are written from.
type Offer struct {
	Name        string
	Description string
	URL         string
	// Terms are the phrases set for this offering in service config; they come first.
	Terms []string
	// Avoid are words this offering's themes never carry (whole words, any case).
	Avoid []string
	// NearMe adds "<theme> near me" variants: for a business people visit, not for software.
	NearMe bool
	// AI are the field writer's themes for this offering.
	AI []string
	// Ideas are Keyword Planner's ideas for this offering (seeds included, with their volumes).
	Ideas []google.KeywordIdea
}

// Input is what the themes are written from.
type Input struct {
	Name        string
	City        string
	CountryCode string
	Offers      []Offer
	// Avoid are words no theme of the tenant carries.
	Avoid []string
	// MinMonthly is the fewest monthly searches a Keyword Planner idea needs to be used.
	MinMonthly int64
}

// countryNames are the countries MarketFlow serves.
var countryNames = map[string]string{"KE": "Kenya", "UG": "Uganda", "TZ": "Tanzania", "RW": "Rwanda", "ET": "Ethiopia",
	"NG": "Nigeria", "GH": "Ghana", "ZA": "South Africa", "US": "United States", "GB": "United Kingdom"}

// risky are words Google's policies flag in search themes or that promise what an ad may not
// (superlatives, guarantees, restricted trades).
var risky = map[string]bool{"best": true, "cheapest": true, "guaranteed": true, "guarantee": true, "cure": true,
	"free": true, "casino": true, "betting": true, "bet": true, "crypto": true, "loan": true, "loans": true, "weapon": true,
	"weapons": true, "cbd": true, "pharmacy": true, "#1": true}

// filler are words that say nothing about what is sold, left out when two phrases are compared.
var filler = map[string]bool{"a": true, "an": true, "and": true, "the": true, "for": true, "of": true, "in": true, "on": true,
	"to": true, "with": true, "by": true, "at": true, "or": true, "your": true, "our": true, "we": true, "you": true, "my": true,
	"near": true, "me": true, "online": true, "service": true, "services": true, "system": true, "company": true, "companies": true,
	"solution": true, "solutions": true, "platform": true, "software": true, "systems": true, "management": true, "app": true, "&": true, "-": true, "one": true, "all": true, "in-one": true}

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

// words are a phrase's lower-case words, punctuation trimmed.
func words(s string) []string {
	var out []string
	for _, w := range strings.Fields(strings.ToLower(s)) {
		if w = strings.Trim(w, ".,!?:;\"'()[]/"); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// content are a phrase's words that say what is sold.
func content(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range words(s) {
		if !filler[w] {
			out[w] = true
		}
	}
	return out
}

// Descriptive reports a name whose words also appear in its own description, so the name is what
// people search ("Data Analytics with Python") and not a brand only its customers know ("TruLoad",
// or "Books" for an invoicing product).
func Descriptive(name, description string) bool {
	nw := content(name)
	if len(nw) == 0 {
		return false
	}
	dw := content(description)
	for w := range nw {
		if !dw[w] {
			return false
		}
	}
	return true
}

// joined are the marks that join two words.
var joined = strings.NewReplacer("-", " ", "/", " ", "_", " ", "|", " ", ",", " ", ":", " ", "+", " ")

// topics are the words of a phrase that say what is sold, without numbers and in the singular.
func topics(s string) map[string]bool {
	out := map[string]bool{}
	for w := range content(joined.Replace(s)) {
		if strings.Trim(w, "0123456789") == "" {
			continue
		}
		out[singular(w)] = true
	}
	return out
}

// singular takes the plural ending off a word: "shops", "classes" and "parties" meet "shop", "class"
// and "party". Short words ("pos") stay as they are.
func singular(w string) string {
	if len(w) <= 3 || strings.HasSuffix(w, "ss") {
		return w
	}
	if stem, ok := strings.CutSuffix(w, "ies"); ok && len(stem) > 1 {
		return stem + "y"
	}
	for _, end := range []string{"sses", "xes", "ches", "shes"} {
		if strings.HasSuffix(w, end) {
			return strings.TrimSuffix(w, "es")
		}
	}
	return strings.TrimSuffix(w, "s")
}

// About reports that text is about what phrase names: it holds more than half of the phrase's words
// that say what is sold. business is the seller's own name, which says nothing about the subject.
// A phrase with no such words ("Services") is about nothing in particular, so it is false.
func About(phrase, text, business string) bool {
	own, have := topics(business), topics(text)
	all, found := 0, 0
	for w := range topics(phrase) {
		if own[w] {
			continue
		}
		all++
		if have[w] {
			found++
		}
	}
	return found*2 > all
}

// carries reports a theme holding one of the words (whole words, any case).
func carries(theme string, avoid []string) bool {
	if len(avoid) == 0 {
		return false
	}
	tw := map[string]bool{}
	for _, w := range words(theme) {
		tw[w] = true
	}
	for _, a := range avoid {
		aw := words(a)
		if len(aw) == 0 {
			continue
		}
		all := true
		for _, w := range aw {
			if !tw[w] {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// related reports a phrase sharing a word with what the offering is about (its terms, the field
// writer's themes and its description), so a Keyword Planner idea about something else is left out.
func related(phrase string, o Offer, in Input) bool {
	about := content(o.Description)
	for _, s := range append(append([]string{}, o.Terms...), o.AI...) {
		for w := range content(s) {
			about[w] = true
		}
	}
	if Descriptive(o.Name, o.Description) || searched(Normal(o.Name), o, in) {
		for w := range content(o.Name) {
			about[w] = true
		}
	}
	for w := range content(phrase) {
		if about[w] {
			return true
		}
	}
	return false
}

// brandOnly reports a theme built on an offering's brand-only name: the bare name or the name with
// a place or "near me" (what the first optimiser wrote, "truload kenya", "books near me").
func brandOnly(theme string, in Input) bool {
	t := Normal(theme)
	places := []string{"", " near me"}
	if in.City != "" {
		places = append(places, " "+Normal(in.City))
	}
	if c := countryNames[strings.ToUpper(in.CountryCode)]; c != "" {
		places = append(places, " "+Normal(c))
	}
	for _, o := range in.Offers {
		n := Normal(o.Name)
		if n == "" || Descriptive(o.Name, o.Description) || searched(n, o, in) {
			continue
		}
		for _, p := range places {
			if t == n+p {
				return true
			}
		}
	}
	return false
}

// searched reports a phrase Keyword Planner counts at least MinMonthly searches a month for, so a
// name people really type ("pos system") is a theme even though it is also the offering's name.
func searched(phrase string, o Offer, in Input) bool {
	for _, id := range o.Ideas {
		if Normal(id.Text) == phrase {
			return id.Monthly >= max(in.MinMonthly, 1)
		}
	}
	return false
}

// offerAvoid are the words an offering's themes never carry: its own and the tenant's.
func offerAvoid(o Offer, in Input) []string {
	return append(append([]string{}, o.Avoid...), in.Avoid...)
}

// pool is one offering's themes in order of preference, before places are added.
func pool(o Offer, in Input) []string {
	volume := map[string]int64{}
	for _, id := range o.Ideas {
		volume[Normal(id.Text)] = id.Monthly
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s = Normal(s); s != "" && !seen[s] && !carries(s, offerAvoid(o, in)) && !brandOnly(s, in) {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, t := range o.Terms {
		add(t)
	}
	// The field writer's themes, the most searched first when Keyword Planner knows them.
	ai := make([]string, 0, len(o.AI))
	for _, t := range o.AI {
		ai = append(ai, Normal(t))
	}
	sort.SliceStable(ai, func(i, j int) bool { return volume[ai[i]] > volume[ai[j]] })
	for _, t := range ai {
		if v, known := volume[t]; known && len(o.Ideas) > 0 && v == 0 {
			continue // Keyword Planner says nobody searches it
		}
		add(t)
	}
	ideas := append([]google.KeywordIdea{}, o.Ideas...)
	sort.SliceStable(ideas, func(i, j int) bool { return ideas[i].Monthly > ideas[j].Monthly })
	for _, id := range ideas {
		if id.Monthly >= max(in.MinMonthly, 1) && related(id.Text, o, in) {
			add(id.Text)
		}
	}
	if Descriptive(o.Name, o.Description) || searched(Normal(o.Name), o, in) {
		add(o.Name)
	}
	return out
}

// Seeds are what Keyword Planner is asked about for an offering: its terms, the field writer's
// themes and its name (so the name's own volume says whether people search it).
func Seeds(o Offer) []string {
	var out []string
	seen := map[string]bool{}
	// The name first: Keyword Planner takes 20 seeds and its volume decides whether the name is used.
	for _, s := range append(append([]string{o.Name}, o.Terms...), o.AI...) {
		if s = Normal(s); s != "" && !seen[s] && Safe(s) {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Candidates are the themes in order of preference: the offerings taken in turn, so every one is
// covered before a second theme of any, then each offering's best themes with the town and the
// country (and "near me" where set), then the business name.
func Candidates(in Input) []string {
	pools := make([][]string, len(in.Offers))
	longest := 0
	for i, o := range in.Offers {
		pools[i] = pool(o, in)
		longest = max(longest, len(pools[i]))
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s = Normal(s); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for k := 0; k < longest; k++ {
		for _, p := range pools {
			if k < len(p) {
				add(p[k])
			}
		}
	}
	country := countryNames[strings.ToUpper(in.CountryCode)]
	const placed = 3 // each offering's best three themes also go with the town and the country
	for k := 0; k < placed; k++ {
		for i, p := range pools {
			if k >= len(p) {
				continue
			}
			if country != "" && !strings.Contains(p[k], Normal(country)) {
				add(p[k] + " " + country)
			}
			if in.City != "" && !strings.Contains(p[k], Normal(in.City)) {
				add(p[k] + " " + in.City)
			}
			if in.Offers[i].NearMe {
				add(p[k] + " near me")
			}
		}
	}
	add(in.Name)
	return out
}

// Unwanted reports a theme the current rules would never write: a brand-only name (alone or with a
// place), one carrying an avoid word of the tenant or of every offering, one that is not Safe, or
// one about none of the offerings (a website page title such as "pricing" or "student login").
// The optimiser removes such themes only where it added them itself.
func Unwanted(theme string, in Input) bool {
	t := Normal(theme)
	if t == "" || !Safe(t) || brandOnly(t, in) || carries(t, in.Avoid) {
		return true
	}
	if t == Normal(in.Name) {
		return false
	}
	about := false
	for _, o := range in.Offers {
		if carries(t, o.Avoid) {
			continue
		}
		if related(t, o, in) {
			about = true
			break
		}
	}
	return !about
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
