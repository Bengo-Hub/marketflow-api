package creative

import "strings"

// maxDefaultHeadline is the longest headline taken from an offering name on its own.
const maxDefaultHeadline = 40

// shortHeadline is an end card headline from an offering name (owner, 2026-12-04: a long service
// name drawn whole shrank the type): the part before a bracket, colon, bar or spaced dash, then at
// most 40 characters cut on a word. The UI's poster form uses the same rule (brief-choices.ts).
// A headline the owner typed is never cut.
func shortHeadline(name string) string {
	full := strings.Join(strings.Fields(name), " ")
	head := full
	if i := strings.IndexAny(head, "(:|"); i > 0 {
		head = head[:i]
	}
	for _, d := range []string{" - ", " – ", " — "} {
		if i := strings.Index(head, d); i > 0 {
			head = head[:i]
		}
	}
	head = strings.TrimSpace(head)
	if head == "" {
		head = full
	}
	r := []rune(head)
	if len(r) <= maxDefaultHeadline {
		return head
	}
	cut := string(r[:maxDefaultHeadline+1])
	if i := strings.LastIndex(cut, " "); i > 10 {
		cut = cut[:i]
	} else {
		cut = string(r[:maxDefaultHeadline])
	}
	return strings.TrimRight(cut, " ,;.")
}
