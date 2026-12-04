package creative

import (
	"net/url"
	"path"
	"sort"
	"strings"
	"unicode"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// Which gathered pictures fit the ad's offering (owner, 2026-12-03: a course ad was offered the
// website's dashboard screenshots, a road at night and a site crew). A picture is judged on what is
// known of it without a model: its description (alt), file name, page address and section, and
// for a stored picture its caption and tags. The offering's own photos and page always fit. Pictures
// that fit come first and only they are ticked; the rest stay offered below them, never hidden.

// fitStopWords are words of an offering that say nothing about what a photo shows.
var fitStopWords = map[string]bool{
	"about": true, "after": true, "also": true, "aged": true, "ages": true, "and": true, "best": true, "bright": true,
	"clean": true, "course": true, "create": true, "first": true, "from": true, "have": true, "into": true,
	"learn": true, "mood": true, "more": true, "name": true, "online": true, "person": true, "photo": true,
	"product": true, "safely": true, "setting": true, "show": true, "simple": true, "steps": true, "that": true,
	"their": true, "them": true, "they": true, "this": true, "those": true, "week": true, "weeks": true,
	"what": true, "when": true, "with": true, "your": true, "background": true, "level": true, "price": true,
	"image": true, "images": true, "picture": true, "pictures": true, "page": true, "home": true,
}

// fitSynonyms are words that show the same thing in a photo; each group's words match each other.
var fitSynonyms = [][]string{
	{"kid", "child", "children", "pupil", "student", "learner", "boy", "girl", "school"},
	{"cod", "program", "programming", "scratch", "python", "developer"},
	{"comput", "laptop", "desktop", "pc"},
	{"class", "classroom", "lesson", "training", "workshop", "bootcamp", "lab"},
	{"art", "drawing", "paint", "creativ", "design"},
	{"game", "gaming"},
	{"robot", "robotic"},
}

// fitStem cuts a common ending so "coding" and "code", "computers" and "computer" compare equal.
func fitStem(w string) string {
	for _, suf := range []string{"ing", "ers", "ies", "er", "es", "s", "e"} {
		if len(w)-len(suf) >= 3 && strings.HasSuffix(w, suf) {
			return strings.TrimSuffix(w, suf)
		}
	}
	return w
}

// fitWords splits text into lower-case stems, breaking camelCase, paths and punctuation.
func fitWords(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, fitStem(strings.ToLower(string(cur))))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case unicode.IsLetter(r):
			if unicode.IsUpper(r) && i > 0 && unicode.IsLower(rs[i-1]) {
				flush()
			}
			cur = append(cur, r)
		default:
			flush()
		}
	}
	flush()
	return out
}

// synonymGroup is the index of the group a stem belongs to, -1 when none.
func synonymGroup(stem string) int {
	for i, g := range fitSynonyms {
		for _, w := range g {
			if stem == fitStem(w) {
				return i
			}
		}
	}
	return -1
}

// offeringTerms are the stems of an offering's name and description worth matching, each once.
func offeringTerms(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range fitWords(text) {
		if len(w) < 3 || fitStopWords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// fitScore counts the offering's terms (or their synonyms) found in what is known of a picture.
func fitScore(terms []string, text string) int {
	words := fitWords(text)
	if len(words) == 0 {
		return 0
	}
	has := map[string]bool{}
	groups := map[int]bool{}
	for _, w := range words {
		has[w] = true
		if g := synonymGroup(w); g >= 0 {
			groups[g] = true
		}
	}
	score := 0
	usedGroup := map[int]bool{}
	for _, t := range terms {
		if has[t] {
			score++
			continue
		}
		if g := synonymGroup(t); g >= 0 && groups[g] && !usedGroup[g] {
			usedGroup[g] = true
			score++
		}
	}
	return score
}

// pickText is what is known of a website picture: its description, file name, page and section.
func pickText(p brandimages.Pick) string {
	parts := []string{p.Alt, p.Section}
	if u, err := url.Parse(p.URL); err == nil {
		file := u.Path
		if inner := u.Query().Get("url"); inner != "" { // an image proxy: the real file
			if iu, err := url.Parse(inner); err == nil {
				file = iu.Path
			}
		}
		parts = append(parts, strings.TrimSuffix(path.Base(file), path.Ext(file)))
	}
	if u, err := url.Parse(p.Page); err == nil {
		parts = append(parts, u.Path)
	}
	return strings.Join(parts, " ")
}

// rankByFit orders the candidates: the offering's own photos and page first, then pictures that fit
// the offering (best first), then the rest; cuts the list to the maximum and ticks only fitting
// pictures. When nothing fits, a note says so in plain words.
// maxPreselectClips is how many fitting clips are ticked at first.
const maxPreselectClips = 1

func rankByFit(out *AssetCandidates, terms []string, rules assetRules, name string) {
	type scored struct {
		c     AssetCandidate
		score int
		order int
	}
	list := make([]scored, len(out.Candidates))
	for i, c := range out.Candidates {
		s := fitScore(terms, c.text)
		if c.Source == AssetFromOffering || c.Source == AssetFromOfficial || c.Source == AssetFromOfferingPage {
			s = 1000 // the offering's own pictures always fit, in their own order
		}
		if c.Source == AssetFromAI && s > 0 {
			s = 500 // made with AI for this offering: right after its own pictures
		}
		if c.Source == AssetFromStock && s > 0 {
			s = 450 // a stock photo found for this offering
		}
		if c.pinned > 0 {
			s = c.pinned // the source knows it shows this offering (a pool item of the same product)
		}
		list[i] = scored{c: c, score: s, order: i}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].order < list[j].order
	})
	if len(list) > rules.Max {
		list = list[:rules.Max]
	}
	out.Candidates = out.Candidates[:0]
	ticked, clips := 0, 0
	for _, s := range list {
		c := s.c
		c.Fits = s.score > 0
		// A clip never takes a picture's place: at most one fitting clip is ticked, apart.
		if c.Kind == "clip" {
			c.Preselected = c.Fits && clips < maxPreselectClips
			if c.Preselected {
				clips++
			}
		} else {
			c.Preselected = c.Fits && ticked < rules.Preselect
			if c.Preselected {
				ticked++
			}
		}
		out.Candidates = append(out.Candidates, c)
	}
	if ticked == 0 && len(out.Candidates) > 0 {
		label := strings.TrimSpace(name)
		if label == "" {
			label = "this offering"
		}
		out.Notes = append(out.Notes, "None of these pictures clearly shows "+label+
			". Tick the ones that fit, make some with AI, or upload photos from your phone.")
	}
}
