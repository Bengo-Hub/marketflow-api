package marketingos

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// Scan is the stored competitor ad research of one business (Tenant.metadata.competitor_scan). The
// research job writes it and ReadScan is its only reader, so the research page, the writers' market
// signals, the knowledge entry and the budget advice all see the same winners.
type Scan struct {
	ScannedAt   string           `json:"scanned_at,omitempty"`
	QuotaUsed   bool             `json:"quota_used"`
	ShareUsed   bool             `json:"share_used"`
	Summary     string           `json:"summary,omitempty"`
	Competitors []ScanCompetitor `json:"competitors"`
}

// ScanCompetitor is one competitor and what its last search found.
type ScanCompetitor struct {
	Query   string       `json:"query"`
	ReadAt  string       `json:"read_at,omitempty"`
	Winners []ScanWinner `json:"winners"`
	// Domain is the website searched for a plain name; Region where it was searched ("anywhere"
	// after an empty answer in the business's own country).
	Domain string `json:"domain,omitempty"`
	Region string `json:"region,omitempty"`
	// Error is why the last search failed; Pending means it was never searched.
	Error   string `json:"error,omitempty"`
	Pending bool   `json:"pending,omitempty"`
}

// ScanWinner is one long-running competitor ad. Its words are never stored, only its shape, how
// long it ran and the fixed labels marketflow-ai put on it.
type ScanWinner struct {
	CreativeID   string      `json:"ad_creative_id,omitempty"`
	Advertiser   string      `json:"advertiser"`
	Format       string      `json:"format"`
	DaysShown    int         `json:"total_days_shown"`
	StillRunning bool        `json:"still_running"`
	Score        float64     `json:"score"`
	DetailsLink  string      `json:"details_link,omitempty"`
	Tags         *WinnerTags `json:"tags,omitempty"`
}

// RegionAnywhere marks a competitor searched in every country.
const RegionAnywhere = "anywhere"

// Competitors is the business's competitor list. Pass EffectiveMeta for a business that may follow
// the shared Forever ones.
func Competitors(meta map[string]any) []string { return readStrings(meta, CompetitorsKey) }

// ReadScan reads the stored research; the zero Scan when there is none. A competitor it cannot read
// is left out rather than losing the others.
func ReadScan(meta map[string]any) Scan {
	var out Scan
	raw, _ := meta[CompetitorScanKey].(map[string]any)
	if raw == nil {
		return out
	}
	out.ScannedAt, out.Summary = str(raw["scanned_at"]), strings.TrimSpace(str(raw["summary"]))
	out.QuotaUsed, _ = raw["quota_used"].(bool)
	out.ShareUsed, _ = raw["share_used"].(bool)
	b, err := json.Marshal(raw["competitors"])
	if err != nil {
		return out
	}
	var list []json.RawMessage
	if json.Unmarshal(b, &list) != nil {
		return out
	}
	for _, e := range list {
		var c ScanCompetitor
		if json.Unmarshal(e, &c) != nil {
			continue
		}
		if c.Winners == nil {
			c.Winners = []ScanWinner{}
		}
		for i := range c.Winners {
			c.Winners[i].Format = strings.ToLower(strings.TrimSpace(c.Winners[i].Format))
			c.Winners[i].Tags = c.Winners[i].Tags.clean()
		}
		out.Competitors = append(out.Competitors, c)
	}
	return out
}

// At is when the research last ran, the zero time when never.
func (s Scan) At() time.Time { return parseTime(s.ScannedAt) }

// Read is when the competitor was last searched, the zero time when never.
func (c ScanCompetitor) Read() time.Time { return parseTime(c.ReadAt) }

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// relevanceUnrelated is the label of a winner that has nothing to do with the business.
const relevanceUnrelated = "unrelated"

// relevanceWeight is how much a winner's closeness to the business counts next to how long it ran.
var relevanceWeight = map[string]float64{"very relevant": 2, "related": 1.5, "loosely related": 0.7}

// Winners are the ads worth learning from, across all competitors, best first: ads that have run,
// without those labelled unrelated to the business and without the same ad twice. Best is how long
// an ad ran, doubled while it still runs, weighed by how close it is to the business.
func (s Scan) Winners() []ScanWinner {
	var out []ScanWinner
	seen := map[string]bool{}
	for _, c := range s.Competitors {
		for _, w := range c.Winners {
			if w.Format == "" || w.DaysShown < 1 || (w.Tags != nil && w.Tags.Relevance == relevanceUnrelated) {
				continue
			}
			if w.CreativeID != "" {
				if seen[w.CreativeID] {
					continue
				}
				seen[w.CreativeID] = true
			}
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].weight() > out[j].weight() })
	return out
}

func (w ScanWinner) weight() float64 {
	n := w.Score
	if n <= 0 {
		n = float64(w.DaysShown)
		if w.StillRunning {
			n *= 2
		}
	}
	if w.Tags != nil {
		if f, ok := relevanceWeight[w.Tags.Relevance]; ok {
			n *= f
		}
	}
	return n
}

// WinnerTags are the decide labels marketflow-ai put on a top winner. They come from fixed lists
// (marketflow-ai adintel/tags.go), so anything that is not a short lowercase label is dropped.
type WinnerTags struct {
	HookType  string `json:"hook_type,omitempty"`
	Angle     string `json:"angle,omitempty"`
	OfferType string `json:"offer_type,omitempty"`
	Relevance string `json:"relevance,omitempty"`
}

// clean drops what is not a label; nil when nothing is left.
func (t *WinnerTags) clean() *WinnerTags {
	if t == nil {
		return nil
	}
	out := WinnerTags{HookType: validTag(t.HookType), Angle: validTag(t.Angle), OfferType: validTag(t.OfferType), Relevance: validTag(t.Relevance)}
	if out == (WinnerTags{}) {
		return nil
	}
	return &out
}

func validTag(s string) string {
	if s == "" || len(s) > 30 {
		return ""
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && r != '_' && r != ' ' {
			return ""
		}
	}
	return s
}
