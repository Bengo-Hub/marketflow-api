package whatsapppool

import (
	"regexp"
	"slices"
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
var ownName = regexp.MustCompile(`\b(?:am|im|this is|its|it is|name is|naitwa|mimi ni|langu ni) `)

// ownNameWords is how many words after that are read as the name, up to the next filler.
const ownNameWords = 3

// callWords are the fillers that call for a person when a name follows: a greeting, or asking to
// talk to somebody.
var callWords = wordSet(`hello hi hey habari hujambo jambo mambo niaje sasa morning afternoon evening
	talk talking speak speaking chat connect contact reach kuongea`)

// mentionWords come before the name of somebody spoken about, not called: "can we talk about Jane",
// "good morning from Jane".
var mentionWords = wordSet(`about from`)

// anyone finds people who want a distributor and do not mind which ("one of the products
// distributors", "is there anyone I can talk to", "natafuta distributor yeyote"). "Someone" counts
// only where it is who they want to reach, not in "someone told me about the gel".
var anyone = regexp.MustCompile(`\b(?:anyone|anybody|any (?:one|body|person)|any of (?:you|them)|whoever|yeyote|yoyote)\b` +
	`|\b(?:any|(?:one|some) of (?:the|your|our)|(?:to|with|for|need|want|find|get|be|become|natafuta|nataka) (?:an?|some|the nearest)|natafuta|nataka) ` +
	`(?:\w+ ){0,3}?(?:distributors?|consultants?|coach|coaches|agents?|sellers?|dealers?|representatives?|advisors?|fbos?)\b` +
	`|\b(?:to|with) some(?:one|body)(?: (?:who|that|to|from|in|near|please|about)\b|$)`)

// wantsAnyone reports whether a message in which no name was recognised asks for whichever
// distributor can help. "A distributor called Mary" is a certain one, known here or not.
func wantsAnyone(text string) bool {
	typed := typedWords(text)
	return !slices.Contains(typed, "called") && !slices.Contains(typed, "named") &&
		anyone.MatchString(strings.Join(typed, " "))
}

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

// typedWords are the words of a message, as many as are read for a name.
func typedWords(text string) []string {
	w := words(text)
	return w[:min(len(w), maxWords)]
}

// ownWords are the words people give as their own name ("I am Jane", "Jane here").
func ownWords(typed []string) map[string]bool {
	own, text := map[string]bool{}, strings.Join(typed, " ")
	for _, at := range ownName.FindAllStringIndex(text, -1) {
		for i, w := range strings.Fields(text[at[1]:]) {
			if i == ownNameWords || fillers[w] {
				break
			}
			own[w] = true
		}
	}
	for i, w := range typed {
		if w == "here" {
			for _, before := range typed[max(0, i-2):i] {
				own[before] = true
			}
		}
	}
	return own
}

// isWord reports whether w is one of the candidate's name words, one letter wrong allowed. Initials
// and numbers ("Brian K", "Glow 2") are left out: a customer who types 2 is not calling anybody.
func (c candidate) isWord(w string) bool {
	if len([]rune(w)) < 3 || strings.ContainsFunc(w, unicode.IsDigit) {
		return false
	}
	for _, n := range append(append([]string{}, c.people...), c.names...) {
		for _, k := range without(words(n), generic) {
			if w == k || oneSlip(w, k) {
				return true
			}
		}
	}
	return false
}

// calledName reads a message that opens by calling for somebody ("Hello Jane, how much is the
// gel?", "I want to talk to Jane Aloe"): sure and maybe are as in matchNames, for the name alone.
// Both are empty when the message does not open that way or the name is the person's own.
func calledName(text string, all []candidate) (sure *candidate, maybe []candidate) {
	typed := typedWords(text)
	start, calls := 0, false
	for start < len(typed) && fillers[typed[start]] {
		if mentionWords[typed[start]] {
			return nil, nil
		}
		calls = calls || callWords[typed[start]]
		start++
	}
	end := start
	for end < len(typed) && slices.ContainsFunc(all, func(c candidate) bool { return c.isWord(typed[end]) }) {
		end++
	}
	if !calls || end == start || ownWords(typed)[typed[start]] {
		return nil, nil
	}
	return matchNames(strings.Join(typed[start:end], " "), all)
}

// bareName lists the businesses a message could name when it is nothing but a name ("Jane").
func bareName(text string, all []candidate) []candidate {
	typed := typedWords(text)
	said, own := without(without(typed, fillers), generic), ownWords(typed)
	if len(said) == 0 || slices.ContainsFunc(said, func(w string) bool { return own[w] }) ||
		slices.ContainsFunc(typed, func(w string) bool { return mentionWords[w] }) {
		return nil
	}
	var out []candidate
	for _, c := range all {
		if !slices.ContainsFunc(said, func(w string) bool { return !c.isWord(w) }) {
			out = append(out, c)
		}
	}
	return out
}

// OnlyGreets reports whether a message to the business known as name says nothing but hello: no
// word beside a greeting, its name or its FBO ID.
func OnlyGreets(text, name string) bool {
	known, c := wordSet(strings.Join(words(name), " ")), candidate{people: []string{name}}
	for _, w := range without(typedWords(idRe.ReplaceAllString(text, " ")), fillers) {
		if !known[w] && !c.isWord(w) {
			return false
		}
	}
	return true
}

// another reads a message in a chat with current for a call to another business. sure is the one
// called for; maybe lists the ones to ask about. A chat is only interrupted for a name the person
// calls or types on its own, never for one inside a sentence, and never when current fits too.
func another(text string, all []candidate, current uuid.UUID) (sure *candidate, maybe []candidate) {
	sure, maybe = calledName(text, all)
	if sure == nil && len(maybe) == 0 {
		maybe = bareName(text, all)
	}
	isCurrent := func(c candidate) bool { return c.id == current }
	if (sure != nil && isCurrent(*sure)) || slices.ContainsFunc(maybe, isCurrent) {
		return nil, nil
	}
	return sure, maybe
}

// matchNames reads a typed message for the business it names. sure is the one it names without
// doubt; otherwise maybe lists the ones it could mean, for the person to choose from.
func matchNames(text string, all []candidate) (sure *candidate, maybe []candidate) {
	typed := typedWords(text)
	said := without(without(typed, fillers), generic)
	if len(said) == 0 {
		return nil, nil
	}
	own := ownWords(typed)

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
// only ever a hint, and only when all of it fits: "my name is Jane Otieno" is not about Paul Otieno.
func compare(said []string, name string, own map[string]bool) (named bool, hits int) {
	key := without(words(name), generic)
	if len(key) == 0 {
		return false, 0
	}
	for w := range own {
		if !slices.ContainsFunc(key, func(k string) bool { return w == k || oneSlip(w, k) }) {
			said, own = without(said, own), nil
			break
		}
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
