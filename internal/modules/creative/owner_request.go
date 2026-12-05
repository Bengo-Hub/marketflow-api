package creative

import "strings"

// The owner's own words from the Studio box ("Describe it in your words", or a "Made for you
// today" idea picked there) are kept on the brief as metadata.request (owner, 2026-12-04: what
// the owner chooses in the Studio must shape the finished ad). Before this they only filled the
// form in the browser and never reached the script writer or the poster.

// metaRequest is the brief metadata key of the owner's words.
const metaRequest = "request"

// maxRequestRunes caps the kept words, the Studio box's own limit.
const maxRequestRunes = 600

// cleanRequest keeps a trimmed string of at most maxRequestRunes; anything else is dropped.
func cleanRequest(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxRequestRunes {
		s = strings.TrimSpace(string(r[:maxRequestRunes]))
	}
	return s, s != ""
}

// withOwnerRequest puts the owner's words first in the script writer's facts, so they survive the
// writer's cut of long facts.
func withOwnerRequest(facts string, briefMeta map[string]any) string {
	req, ok := cleanRequest(briefMeta[metaRequest])
	if !ok {
		return facts
	}
	line := "The owner's request in their own words (follow its angle, moment and hook; the length, size and video type are already set): " + req
	if strings.TrimSpace(facts) != "" {
		line += "\n" + facts
	}
	// marketflow-ai refuses facts over 3000 characters; the request goes first, so the cut takes the tail.
	if r := []rune(line); len(r) > maxScriptFactsRunes {
		line = string(r[:maxScriptFactsRunes])
	}
	return line
}

// maxScriptFactsRunes stays under marketflow-ai's 3000 character limit on a script's facts.
const maxScriptFactsRunes = 2900
