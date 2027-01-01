// Package assistant works out how a business's chat assistant introduces itself: who speaks and for
// which business, "Herine from Health & Glow". Before, it carried the business's name as if that
// were its own ("I'm Herine Health & Glow"; owner, 1 January 2027).
//
// One rule for every business, so a new one needs no setting up:
//   - the name the business chose (MetaKey in tenant metadata), else
//   - for a Forever distributor, whose business is a person, the first name in the business's name, else
//   - Vera.
//
// The public profile, the chat window and Vera's replies all read For.
package assistant

import (
	"html"
	"strings"
	"unicode"

	"github.com/bengobox/marketflow-api/internal/flp"
)

const (
	// Default speaks for a business that names nobody.
	Default = "Vera"
	// MetaKey in tenant metadata is the name the business chose for its assistant.
	MetaKey = "assistant_name"
	// maxName bounds a chosen name.
	maxName = 40
	// foreverRole stands in for the business of a distributor who trades under their own name
	// (owner, 1 January 2027: the coach, not "Forever Business Owner").
	foreverRole = "your Forever Health & Wellness Coach"
)

// Intro is how the assistant introduces itself.
type Intro struct {
	// Name is who speaks: "Herine".
	Name string `json:"name"`
	// From is the business without the name of the person: "Health & Glow". Empty when the business
	// is the person ("Jane Doe").
	From string `json:"from,omitempty"`
	// Line follows "I'm": "Herine from Health & Glow", "Jane, your Forever Health &
	// Wellness Coach".
	Line string `json:"line"`
}

// For is the introduction of one business. chosen is the stored MetaKey value, any type.
func For(businessType, business string, chosen any) Intro {
	business = tidy(business)
	forever := strings.EqualFold(strings.TrimSpace(businessType), flp.BusinessType)
	person, from := "", business
	if forever {
		person, from = split(business)
	}
	name := Chosen(chosen)
	switch {
	case name == "" && person != "":
		name = person
	case name == "":
		name = Default
	case !strings.EqualFold(name, person) && person != "" && from != "":
		// Another person speaks for the business, so its name stays whole.
		from = business
	}
	in := Intro{Name: name, From: from}
	switch {
	case from != "":
		in.Line = name + " from " + from
	case forever:
		in.Line = name + ", " + foreverRole
	default:
		in.Line = name
	}
	return in
}

// Chosen is a stored name when it can be one: letters with spaces, dots, apostrophes and hyphens.
func Chosen(v any) string {
	s, _ := v.(string)
	s = strings.Join(strings.Fields(s), " ")
	if s == "" || len([]rune(s)) > maxName {
		return ""
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsMark(r) && !strings.ContainsRune(" .'’-", r) {
			return ""
		}
	}
	return s
}

// titles stand before a person's name.
var titles = words(`mr mrs ms miss madam sir dr prof eng rev pastor bishop mama baba mwalimu`)

// trade are words of a business's name, never a person's: "The FBO Health Coach" names nobody, and
// in "Jane Health & Glow" they are where the business begins.
var trade = words(`a an and the my your our best top fbo fbos health healthy wellness wellnes wellbeing glow glowing
	beauty beautiful aloe forever living shop shops store stores boutique product products care life lifestyle nutrition
	nutritionist natural naturals nature skincare skin hair body cosmetics collection hub world centre center clinic
	solutions enterprise enterprises company agency group global organics organic herbal herbs fitness fit spa team
	essentials distributor distributors distributorship business network marketing international kenya uganda tanzania
	africa nairobi mombasa kisumu online coach coaching golden gold pure green royal bee honey sonya supplements
	remedies family market mart ventures services investments trading brand brands`)

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// split parts a distributor's business name into the person's first name and their business.
// person is "" when the name opens with no person; from is "" when the name is the person alone.
func split(business string) (person, from string) {
	w := strings.Fields(business)
	if len(w) > 1 && titles[key(w[0])] {
		w = w[1:]
	}
	if len(w) == 0 {
		return "", business
	}
	first, owns := strings.CutSuffix(strings.ReplaceAll(w[0], "’", "'"), "'s")
	first = strings.Trim(first, ".,:-|")
	if !firstName(first) {
		return "", business
	}
	if owns {
		return first, business // "Jane's Aloe Shop"
	}
	rest := w[1:]
	for len(rest) > 0 && (key(rest[0]) == "" || joins[key(rest[0])]) {
		rest = rest[1:] // "Jane - Health & Glow", "Jane from Health & Glow"
	}
	for i, r := range rest {
		if k := key(r); !trade[k] || k == "fbo" {
			continue
		}
		if i == 0 {
			return first, strings.Join(rest, " ")
		}
		return first, business // "Jane Doe Health Store": a surname stands before the business
	}
	return first, ""
}

// joins stand between a person and their business.
var joins = words(`of at from by with`)

// firstName reports a word a person can be called by: two letters or more, no trade word.
func firstName(s string) bool {
	if len([]rune(s)) < 2 || trade[strings.ToLower(s)] {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsMark(r) && r != '\'' && r != '-' {
			return false
		}
	}
	return true
}

func key(s string) string {
	return strings.ToLower(strings.TrimFunc(s, func(r rune) bool { return !unicode.IsLetter(r) }))
}

// legal are the endings of a registered name that nobody says aloud.
var legal = words(`limited ltd llc plc inc`)

// tidy is a business name the way it is said: no legal ending, and "THE CORNER CAFE LIMITED" as
// "The Corner Cafe". Short words in capitals (BOI, MCCL) may be initials and stay.
func tidy(name string) string {
	w := strings.Fields(html.UnescapeString(name))
	for len(w) > 1 && legal[key(w[len(w)-1])] {
		w = w[:len(w)-1]
		w[len(w)-1] = strings.TrimRight(w[len(w)-1], ",")
	}
	all := strings.Join(w, " ")
	if len(w) < 2 || strings.ToUpper(all) != all {
		return all
	}
	for i, s := range w {
		k := key(s)
		if len([]rune(k)) <= 3 && (!trade[k] || k == "fbo") {
			continue
		}
		r := []rune(strings.ToLower(s))
		for j, c := range r {
			if unicode.IsLetter(c) {
				r[j] = unicode.ToUpper(c)
				break
			}
		}
		w[i] = string(r)
	}
	return strings.Join(w, " ")
}
