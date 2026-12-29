package compliance

import (
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"github.com/microcosm-cc/bluemonday"
)

// Allow passes c for the signed-in person's request. False means the refusal is already answered:
// 409 compliance_review with the findings, or 503 compliance_unavailable.
func (g *Gate) Allow(w http.ResponseWriter, r *http.Request, c Check) bool {
	if !g.On(r.Context()) {
		return true
	}
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims != nil && c.By == nil {
		if id, err := uuid.Parse(claims.Subject); err == nil {
			c.By = &id
		}
	}
	Request(w)
	ctx, cancel := Patience(r.Context())
	defer cancel()
	err := g.Pass(ctx, c)
	if err != nil {
		Write(w, err)
	}
	return err == nil
}

// Fields reads the named texts of m, in the order given; label names what they belong to
// ("message 2"), "" for nothing.
func Fields(label string, m map[string]any, keys ...string) []Line {
	var out []Line
	for _, k := range keys {
		s, _ := m[k].(string)
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		name := strings.ReplaceAll(k, "_", " ")
		if label != "" {
			name = label + " " + name
		}
		out = append(out, Line{Key: name, Text: s})
	}
	return out
}

// Each reads the named texts of every entry of list, called "<label> 1", "<label> 2".
func Each(label string, list []map[string]any, keys ...string) []Line {
	var out []Line
	for i, m := range list {
		out = append(out, Fields(fmt.Sprintf("%s %d", label, i+1), m, keys...)...)
	}
	return out
}

var noTags = bluemonday.StrictPolicy().AddSpaceWhenStrippingTag(true)

// HTML is the text a visitor reads on a page written in HTML.
func HTML(key, page string) []Line {
	text := strings.Join(strings.Fields(html.UnescapeString(noTags.Sanitize(page))), " ")
	if text == "" {
		return nil
	}
	return []Line{{Key: key, Text: text}}
}

// Same reports whether two sets of lines say the same, in any order, so saving a page or a sequence
// without changing its words reads nothing again.
func Same(a, b []Line) bool {
	sorted := func(in []Line) []Line {
		out := clean(in)
		sort.Slice(out, func(i, j int) bool { return out[i].Key+"\x00"+out[i].Text < out[j].Key+"\x00"+out[j].Text })
		return out
	}
	return Hash(sorted(a)) == Hash(sorted(b))
}
