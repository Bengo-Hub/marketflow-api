package searchthemes

import (
	"context"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// KeyVocab is the search theme vocabulary: a JSON object with one entry per offering, keyed by the
// offering page's host ("truload.codevertexafrica.com") or the offering's name in lower case, and
// "*" for the whole tenant. Each entry may hold terms (phrases to use first), avoid (words its
// themes never carry), near_me (true or false) and, under "*", min_monthly (the fewest monthly
// searches a Keyword Planner idea needs, default 10). Platform row, tenant fields over it.
const KeyVocab = "ads.search_themes.vocab"

// defaultMinMonthly is the documented fallback for "*".min_monthly.
const defaultMinMonthly = 10

// Business is what the themes are built for: its name, town, country and offerings (Name,
// Description and URL of each are read).
type Business struct {
	Name, City, Country string
	Offers              []Offer
}

// Writer returns the field writer's themes for one offering, nil when it cannot.
type Writer func(ctx context.Context, o Offer, avoid []string) []string

// IdeaSource returns Keyword Planner's ideas around the seeds and the page.
type IdeaSource func(ctx context.Context, seeds []string, page string) ([]google.KeywordIdea, error)

// OffersOf reads a tenant's offerings (metadata "offerings": name, description, url).
func OffersOf(meta map[string]any) []Offer {
	list, _ := meta["offerings"].([]any)
	var out []Offer
	for _, x := range list {
		m, _ := x.(map[string]any)
		name, _ := m["name"].(string)
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		d, _ := m["description"].(string)
		u, _ := m["url"].(string)
		out = append(out, Offer{Name: name, Description: strings.TrimSpace(d), URL: strings.TrimSpace(u)})
	}
	return out
}

// Build is the Input for a tenant: the vocabulary from service config, and per offering the
// writer's themes and Keyword Planner's ideas. write or ideas may be nil; an idea source that
// fails (an account without Basic API access, a quota) leaves that offering without volumes.
func Build(ctx context.Context, db *ent.Client, tid uuid.UUID, b Business, write Writer, ideas IdeaSource) Input {
	vocab := readVocab(svcconfig.Object(ctx, db, tid, KeyVocab))
	all := vocab["*"]
	in := Input{Name: b.Name, City: b.City, CountryCode: b.Country, Avoid: all.Avoid, MinMonthly: defaultMinMonthly}
	if all.MinMonthly > 0 {
		in.MinMonthly = all.MinMonthly
	}
	for _, base := range b.Offers {
		off := Offer{Name: base.Name, Description: base.Description, URL: base.URL, NearMe: true}
		if all.NearMe != nil {
			off.NearMe = *all.NearMe
		}
		if e, ok := vocabFor(vocab, off); ok {
			off.Terms, off.Avoid = e.Terms, e.Avoid
			if e.NearMe != nil {
				off.NearMe = *e.NearMe
			}
		}
		if write != nil {
			off.AI = write(ctx, off, append(append([]string{}, off.Avoid...), in.Avoid...))
		}
		if ideas != nil {
			page := ""
			if u, err := url.Parse(off.URL); err == nil && u.Scheme == "https" {
				page = off.URL
			}
			if got, err := ideas(ctx, Seeds(off), page); err == nil {
				off.Ideas = got
			}
		}
		in.Offers = append(in.Offers, off)
	}
	return in
}

// vocabEntry is one entry of KeyVocab.
type vocabEntry struct {
	Terms, Avoid []string
	NearMe       *bool
	MinMonthly   int64
}

func readVocab(m map[string]any) map[string]vocabEntry {
	out := map[string]vocabEntry{}
	for k, v := range m {
		e, ok := v.(map[string]any)
		if !ok {
			continue
		}
		ve := vocabEntry{Terms: strs(e["terms"]), Avoid: strs(e["avoid"])}
		if b, ok := e["near_me"].(bool); ok {
			ve.NearMe = &b
		}
		if n, ok := e["min_monthly"].(float64); ok && n >= 0 {
			ve.MinMonthly = int64(n)
		}
		out[strings.ToLower(strings.TrimSpace(k))] = ve
	}
	return out
}

// vocabFor is the entry of an offering: by its page's host first, then by its name.
func vocabFor(v map[string]vocabEntry, o Offer) (vocabEntry, bool) {
	if u, err := url.Parse(o.URL); err == nil && u.Host != "" {
		if e, ok := v[strings.ToLower(u.Hostname())]; ok {
			return e, true
		}
	}
	e, ok := v[strings.ToLower(strings.TrimSpace(o.Name))]
	return e, ok
}

// strs reads a JSON list of strings, skipping blanks and anything that is not a string.
func strs(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}
