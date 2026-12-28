package google

import (
	"regexp"
	"strings"
)

var (
	gaqlField  = regexp.MustCompile(`\b([a-z_]+)\.[a-z_.]+`)
	gaqlQuoted = regexp.MustCompile(`'(?:\\.|[^'\\])*'`)
)

// withFilterFields adds to a query's SELECT the fields it filters or sorts on. Google refuses a query
// that filters on another resource's field without selecting it
// (EXPECTED_REFERENCED_FIELD_IN_SELECT_CLAUSE), and the step behind it then does nothing. Fifteen
// queries had this fault up to 2026-12-28, so every query is completed here instead.
// Segments and metrics are left out: they need no selecting, and a selected segment splits the rows.
func withFilterFields(q string) string {
	head, filter, ok := strings.Cut(q, " WHERE ")
	fields, from, isSelect := strings.Cut(strings.TrimPrefix(head, "SELECT "), " FROM ")
	if !ok || !isSelect {
		return q
	}
	have := map[string]bool{}
	for _, f := range strings.Split(fields, ",") {
		have[strings.TrimSpace(f)] = true
	}
	// Quoted values can hold dots of their own (a page address).
	for _, m := range gaqlField.FindAllStringSubmatch(gaqlQuoted.ReplaceAllString(filter, "''"), -1) {
		if name, resource := m[0], m[1]; resource != strings.TrimSpace(from) && resource != "segments" && resource != "metrics" && !have[name] {
			have[name] = true
			fields += ", " + name
		}
	}
	return "SELECT " + fields + " FROM " + from + " WHERE " + filter
}
