package whatsapppool

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

// candidate is a business with every name a person may know it by.
type candidate struct {
	id     uuid.UUID
	slug   string   // its FBO ID
	names  []string // the business's names
	people []string // who runs it, owners first
}

// shown is the name a customer sees: the person who runs the business, else the business.
func (c candidate) shown() string {
	for _, n := range append(append([]string{}, c.people...), c.names...) {
		if n != "" {
			return n
		}
	}
	return ""
}

// fillers are the words around a name in a message, English and Swahili.
var fillers = wordSet(`a about all am and any are asking at can chat connect contact contacting could do for
	from get good hello help hey hi how i in is it kindly know like looking me message morning afternoon
	evening my need of on or please reach see speak speaking talk talking thank thanks that the to want
	wanted we with would yes you your habari hujambo jambo mambo naomba nataka niaje sasa kuongea na
	tafadhali mr mrs ms miss dr sir madam`)

// generic words appear in many Forever business names, so they name nobody.
var generic = wordSet(`fbo forever living products product business owner distributor the and of health
	wellness wellnes beauty shop store coach team mr mrs ms miss dr`)

// ownName finds people naming themselves ("I am Jane", "my name is Jane", "naitwa Jane").
var ownName = regexp.MustCompile(`\b(?:i am|im|this is|name is|naitwa|mimi ni|langu ni) (\S+)`)

// maxWords is how much of a long message is read for a name.
const maxWords = 60

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

// words splits s into lower-case words; an apostrophe joins, so O'Brien is one word.
func words(s string) []string {
	s = strings.NewReplacer("'", "", "’", "").Replace(strings.ToLower(s))
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func without(list []string, drop map[string]bool) []string {
	out := make([]string, 0, len(list))
	for _, w := range list {
		if !drop[w] {
			out = append(out, w)
		}
	}
	return out
}

// matchNames reads a typed message for the business it names. sure is the one it names without
// doubt; otherwise maybe lists the ones it could mean, for the person to choose from.
func matchNames(text string, all []candidate) (sure *candidate, maybe []candidate) {
	typed := words(text)
	if len(typed) > maxWords {
		typed = typed[:maxWords]
	}
	said := without(without(typed, fillers), generic)
	if len(said) == 0 {
		return nil, nil
	}
	own := map[string]bool{}
	for _, m := range ownName.FindAllStringSubmatch(strings.Join(typed, " "), -1) {
		own[m[1]] = true
	}

	var named, possible []candidate
	most := 0
	for _, c := range all {
		isNamed, hits := false, 0
		for _, n := range c.names {
			ok, h := compare(said, n, own)
			if len(without(words(n), generic)) > 1 && h == 1 {
				h = 0 // one ordinary word of a business name ("glow") is not a hint
			}
			isNamed, hits = isNamed || ok, max(hits, h)
		}
		for _, n := range c.people {
			ok, h := compare(said, n, own)
			isNamed, hits = isNamed || ok, max(hits, h)
		}
		if isNamed {
			named = append(named, c)
			continue
		}
		if hits > most {
			most, possible = hits, nil
		}
		if hits > 0 && hits == most {
			possible = append(possible, c)
		}
	}
	if len(named) == 1 {
		return &named[0], nil
	}
	if len(named) > 1 {
		return nil, named
	}
	return nil, possible
}

// compare reports whether said names the person or business called name, and how many of its words
// were found (one letter wrong in a long word still counts as found). It is named when the message
// holds the whole name, or holds nothing but words of it. A name people give as their own is
// only ever a hint.
func compare(said []string, name string, own map[string]bool) (named bool, hits int) {
	key := without(words(name), generic)
	if len(key) == 0 {
		return false, 0
	}
	exact := map[string]bool{}
	theirs := false
	for _, k := range key {
		for _, w := range said {
			if w == k {
				exact[k] = true
				theirs = theirs || own[w]
			}
		}
		if exact[k] {
			hits++
			continue
		}
		for _, w := range said {
			if oneSlip(w, k) {
				hits++
				theirs = theirs || own[w]
				break
			}
		}
	}
	if len(exact) == 0 || theirs {
		return false, hits
	}
	onlyName := true
	for _, w := range said {
		onlyName = onlyName && exact[w]
	}
	return onlyName || (len(key) > 1 && len(exact) == len(wordSet(strings.Join(key, " ")))), hits
}

// oneSlip reports whether two words of five letters or more differ by one letter changed, added,
// left out or swapped with its neighbour.
func oneSlip(a, b string) bool {
	x, y := []rune(a), []rune(b)
	if len(x) > len(y) {
		x, y = y, x
	}
	if len(x) < 5 || len(y)-len(x) > 1 {
		return false
	}
	i := 0
	for i < len(x) && x[i] == y[i] {
		i++
	}
	if len(x) == len(y) {
		if i == len(x) {
			return true
		}
		if string(x[i+1:]) == string(y[i+1:]) {
			return true
		}
		return i+1 < len(x) && x[i] == y[i+1] && x[i+1] == y[i] && string(x[i+2:]) == string(y[i+2:])
	}
	return string(x[i:]) == string(y[i+1:])
}
