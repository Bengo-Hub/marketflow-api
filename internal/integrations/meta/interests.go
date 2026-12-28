package meta

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Interests, the audience signal of a Meta ad (owner, 2026-12-28). With Advantage+ audience on they
// are where Meta starts looking and it goes beyond them when it expects better results
// (targeting-expansion/advantage-audience, read 2026-12-28); an interest is named by its id from the
// targeting search (GET /search?type=adinterest, audiences/reference/targeting-search).

// Interest is one interest Meta's ad targeting knows.
type Interest struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// MaxInterests bounds the interests of one ad set.
const MaxInterests = 8

// SearchInterests finds the interests Meta lists for a word, best first.
func (c *Client) SearchInterests(ctx context.Context, token, q string, limit int) ([]Interest, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, fmt.Errorf("meta interest search: a word is required")
	}
	if limit < 1 || limit > 50 {
		limit = 10
	}
	v := url.Values{"type": {"adinterest"}, "q": {q}, "limit": {strconv.Itoa(limit)}, "access_token": {token}}
	var out struct {
		Data []Interest `json:"data"`
	}
	if err := c.getJSON(ctx, "/search?"+v.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta interest search: %w", err)
	}
	return out.Data, nil
}

// PlainName is an interest's name without the category Meta adds: "Skin care (cosmetics)" is
// "Skin care".
func (i Interest) PlainName() string {
	name, _, _ := strings.Cut(i.Name, " (")
	return strings.TrimSpace(name)
}

// interestSpec is the flexible_spec of a list of interests: people with any of them.
func interestSpec(list []Interest) []map[string]any {
	return []map[string]any{{"interests": cleanInterests(list)}}
}

// cleanInterests drops entries without an id, repeats and everything past MaxInterests.
func cleanInterests(list []Interest) []Interest {
	out, seen := []Interest{}, map[string]bool{}
	for _, i := range list {
		if i.ID = strings.TrimSpace(i.ID); i.ID == "" || seen[i.ID] || len(out) == MaxInterests {
			continue
		}
		seen[i.ID] = true
		out = append(out, i)
	}
	return out
}

// HasDetailedTargeting reports a spec that already names interests, behaviours or custom audiences.
func HasDetailedTargeting(t map[string]any) bool {
	for _, k := range []string{"flexible_spec", "interests", "behaviors", "custom_audiences"} {
		if list, ok := t[k].([]any); ok && len(list) > 0 {
			return true
		}
	}
	return false
}

// WithInterests is the targeting spec with these interests added; the given spec is not changed.
func WithInterests(t map[string]any, list []Interest) map[string]any {
	next := make(map[string]any, len(t)+1)
	for k, v := range t {
		next[k] = v
	}
	next["flexible_spec"] = interestSpec(list)
	return next
}

// LoginEnded reports that Meta ended the login behind a token (code 190: a changed password, a
// security check, or access removed). Trying again cannot help; connecting Meta again does.
func LoginEnded(err error) bool {
	var ge *GraphError
	return errors.As(err, &ge) && ge.Code == 190
}

// LoginEndedText is what people read for LoginEnded.
const LoginEndedText = "Meta ended this login (a changed password or a security check does that). Connect Meta again in Settings, Integrations."
