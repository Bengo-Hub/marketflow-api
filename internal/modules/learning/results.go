package learning

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/google/uuid"
)

// The learning loop (Sprint 20 #78): which hooks, video tiers and offerings bring leads and sales,
// worked out from the business's own stored rows (the ad metrics of campaigns made from Studio
// ads, and the leads those campaigns brought), with no model call. The result is a few plain
// lines kept in Tenant.metadata.marketing_results; the content planner reads them, and the team's
// brand context shows them after the owner's own learnings (marketingos.Context), so every
// specialist works from what converts.

// ResultsKey is where the results live in Tenant.metadata. Only the learning loop writes it.
const ResultsKey = "marketing_results"

// Results is the stored summary.
type Results struct {
	Lines []string `json:"lines"`
	// Winners are the business's own ads that worked, best first, for the writers' market block.
	Winners    []string  `json:"winners,omitempty"`
	WindowDays int       `json:"window_days"`
	ComputedAt time.Time `json:"computed_at"`
}

// ResultLines reads the stored lines from tenant metadata (nil when none).
func ResultLines(meta map[string]any) []string {
	raw, ok := meta[ResultsKey].(map[string]any)
	if !ok {
		return nil
	}
	list, _ := raw["lines"].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// Bounds of one computation: the rows read and the lines kept.
const (
	maxMetricRows = 20000
	maxLines      = 5
	hookLen       = 90
)

// Group is one hook, tier or offering's totals.
type Group struct {
	Name  string
	Spend float64
	Leads int64
	Sales int
}

// CostPerLead is spend per lead (0 when no leads).
func (g Group) CostPerLead() float64 {
	if g.Leads == 0 {
		return 0
	}
	return g.Spend / float64(g.Leads)
}

// Compute reads the window's ad metrics and leads and returns the summary lines. minLeads is the
// fewest leads a hook, tier or offering needs before it is judged (a guess on two leads misleads).
func Compute(ctx context.Context, db *ent.Client, tenantID uuid.UUID, windowDays, minLeads int, now time.Time) ([]string, error) {
	since := now.UTC().AddDate(0, 0, -windowDays)
	camps, err := db.Campaign.Query().Where(campaign.TenantIDEQ(tenantID), campaign.CreativeVersionIDNotNil()).
		Order(ent.Desc(campaign.FieldUpdatedAt)).Limit(1000).All(ctx)
	if err != nil || len(camps) == 0 {
		return nil, err
	}
	campIDs := make([]uuid.UUID, 0, len(camps))
	versionOf := map[uuid.UUID]uuid.UUID{}
	versionIDs := make([]uuid.UUID, 0, len(camps))
	for _, c := range camps {
		campIDs = append(campIDs, c.ID)
		if c.CreativeVersionID != nil {
			versionOf[c.ID] = *c.CreativeVersionID
			versionIDs = append(versionIDs, *c.CreativeVersionID)
		}
	}
	metrics, err := db.AdMetrics.Query().Where(admetrics.TenantID(tenantID), admetrics.CampaignIDIn(campIDs...), admetrics.DateGTE(since)).
		Limit(maxMetricRows).All(ctx)
	if err != nil || len(metrics) == 0 {
		return nil, err
	}
	currency := mainCurrency(metrics)
	sales := map[uuid.UUID]int{}
	sold, err := db.Lead.Query().Where(lead.TenantID(tenantID), lead.CampaignIDIn(campIDs...), lead.ConvertedAtGTE(since)).
		Limit(maxMetricRows).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, l := range sold {
		if l.CampaignID != nil {
			sales[*l.CampaignID]++
		}
	}
	versions, err := db.CreativeVersion.Query().Where(creativeversion.TenantID(tenantID), creativeversion.IDIn(versionIDs...)).All(ctx)
	if err != nil {
		return nil, err
	}
	vByID := map[uuid.UUID]*ent.CreativeVersion{}
	briefIDs := make([]uuid.UUID, 0, len(versions))
	for _, v := range versions {
		vByID[v.ID] = v
		briefIDs = append(briefIDs, v.BriefID)
	}
	briefs, err := db.CreativeBrief.Query().Where(creativebrief.TenantID(tenantID), creativebrief.IDIn(briefIDs...)).All(ctx)
	if err != nil {
		return nil, err
	}
	offeringOf := map[uuid.UUID]string{}
	for _, b := range briefs {
		name, _ := b.Offering["name"].(string)
		offeringOf[b.ID] = strings.TrimSpace(name)
	}

	hooks, tiers, offerings := map[string]*Group{}, map[string]*Group{}, map[string]*Group{}
	add := func(set map[string]*Group, name string, spend float64, leads int64, sales int) {
		if name == "" {
			return
		}
		g := set[name]
		if g == nil {
			g = &Group{Name: name}
			set[name] = g
		}
		g.Spend += spend
		g.Leads += leads
		g.Sales += sales
	}
	type totals struct {
		spend float64
		leads int64
	}
	perCampaign := map[uuid.UUID]*totals{}
	for _, m := range metrics {
		if m.Currency != "" && m.Currency != currency {
			continue
		}
		t := perCampaign[m.CampaignID]
		if t == nil {
			t = &totals{}
			perCampaign[m.CampaignID] = t
		}
		t.spend += m.Spend
		t.leads += m.Leads + m.Conversions
	}
	for cid, t := range perCampaign {
		v := vByID[versionOf[cid]]
		if v == nil {
			continue
		}
		add(hooks, hookOf(v), t.spend, t.leads, sales[cid])
		add(tiers, tierOf(v), t.spend, t.leads, sales[cid])
		add(offerings, offeringOf[v.BriefID], t.spend, t.leads, sales[cid])
	}
	return Summarise(values(hooks), values(tiers), values(offerings), currency, minLeads, windowDays), nil
}

// Summarise writes at most five lines: the best hooks, the tiers side by side, the offering that
// brings leads cheapest and the one that sells most. Groups under minLeads are left out.
func Summarise(hooks, tiers, offerings []Group, currency string, minLeads, windowDays int) []string {
	judged := func(list []Group) []Group {
		var out []Group
		for _, g := range list {
			if g.Leads >= int64(minLeads) && g.Spend > 0 {
				out = append(out, g)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].CostPerLead() == out[j].CostPerLead() {
				return out[i].Name < out[j].Name
			}
			return out[i].CostPerLead() < out[j].CostPerLead()
		})
		return out
	}
	money := func(v float64) string { return strings.TrimSpace(fmt.Sprintf("%s %s", currency, commas(v))) }
	var lines []string
	if hs := judged(hooks); len(hs) > 0 {
		best := hs[0]
		line := fmt.Sprintf("Best hook in the last %d days: \"%s\", %d leads at %s each", windowDays, best.Name, best.Leads, money(best.CostPerLead()))
		if len(hs) > 1 {
			line += fmt.Sprintf(" (the dearest hook cost %s a lead)", money(hs[len(hs)-1].CostPerLead()))
		}
		lines = append(lines, line+".")
		if len(hs) > 2 {
			lines = append(lines, fmt.Sprintf("Second best hook: \"%s\", %s a lead.", hs[1].Name, money(hs[1].CostPerLead())))
		}
	}
	if ts := judged(tiers); len(ts) > 0 {
		parts := make([]string, 0, len(ts))
		for _, t := range ts {
			parts = append(parts, fmt.Sprintf("%s videos %s a lead", t.Name, money(t.CostPerLead())))
		}
		lines = append(lines, "By video type: "+strings.Join(parts, ", ")+".")
	}
	os := judged(offerings)
	if len(os) > 0 {
		lines = append(lines, fmt.Sprintf("Cheapest leads: %s at %s each.", os[0].Name, money(os[0].CostPerLead())))
	}
	if top := topSeller(offerings); top.Sales > 0 {
		lines = append(lines, fmt.Sprintf("Most sales from ads: %s, %d sales from %d leads.", top.Name, top.Sales, top.Leads))
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	return lines
}

func topSeller(list []Group) Group {
	var best Group
	for _, g := range list {
		if g.Sales > best.Sales || (g.Sales == best.Sales && g.Sales > 0 && g.Name < best.Name) {
			best = g
		}
	}
	return best
}

// Save stores the lines (an empty list clears them) with one atomic metadata merge.
func Save(ctx context.Context, db *ent.Client, tenantID uuid.UUID, lines []string, windowDays int, now time.Time) error {
	return SaveWithWinners(ctx, db, tenantID, lines, nil, windowDays, now)
}

// SaveWithWinners is Save with the business's own winning ads (creative_insights.go).
func SaveWithWinners(ctx context.Context, db *ent.Client, tenantID uuid.UUID, lines, winners []string, windowDays int, now time.Time) error {
	if lines == nil {
		lines = []string{}
	}
	return metastore.SetKeys(ctx, db, tenantID, map[string]any{ResultsKey: Results{Lines: lines, Winners: winners, WindowDays: windowDays, ComputedAt: now.UTC()}})
}

// WinnerLines reads the stored own winners from tenant metadata (nil when none).
func WinnerLines(meta map[string]any) []string {
	raw, ok := meta[ResultsKey].(map[string]any)
	if !ok {
		return nil
	}
	list, _ := raw["winners"].([]any)
	var out []string
	for _, v := range list {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// OpeningHook is the hook a version really opens on: the known hook its first scene's voice-over
// or caption starts with, so an owner's swap and an A/B's hook B (metadata.hook_variant) count as
// what was shown. Otherwise it is the scorer's chosen hook, the script's first, or the headline.
func OpeningHook(v *ent.CreativeVersion) string {
	var known []string
	chosen := ""
	if h, _ := v.Metadata["hook_variant"].(string); h != "" {
		known = append(known, h)
	}
	if list, ok := v.Metadata["hook_scores"].([]any); ok {
		for _, e := range list {
			m, _ := e.(map[string]any)
			h, _ := m["hook"].(string)
			known = append(known, h)
			if m["chosen"] == true {
				chosen = h
			}
		}
	}
	first := ""
	if script, ok := v.Copy["script"].(map[string]any); ok {
		hs, _ := script["hooks"].([]any)
		for i, e := range hs {
			h, _ := e.(string)
			known = append(known, h)
			if i == 0 {
				first = h
			}
		}
		if scenes, _ := script["scenes"].([]any); len(scenes) > 0 {
			scene, _ := scenes[0].(map[string]any)
			for _, key := range []string{"voiceover", "caption"} {
				line, _ := scene[key].(string)
				for _, h := range known {
					if n := plainWords(h); n != "" && strings.HasPrefix(plainWords(line)+" ", n+" ") {
						return h
					}
				}
			}
		}
	}
	headline, _ := v.Copy["headline"].(string)
	for _, h := range []string{chosen, first, headline} {
		if strings.TrimSpace(h) != "" {
			return h
		}
	}
	return ""
}

var voiceTag = regexp.MustCompile(`\[[^\]]*\]`)

// plainWords is a line's words alone: no voice tags, case or punctuation.
func plainWords(s string) string {
	s = voiceTag.ReplaceAllString(strings.ToLower(s), " ")
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }), " ")
}

// hookOf is the version's proven hook (a dynamic boost's winner), else OpeningHook, on one line,
// cut to hookLen.
func hookOf(v *ent.CreativeVersion) string {
	h := ProvenHookOf(v.Metadata)
	if h == "" {
		h = OpeningHook(v)
	}
	pick := strings.Join(strings.Fields(h), " ")
	if r := []rune(pick); len(r) > hookLen {
		pick = string(r[:hookLen]) + "..."
	}
	return pick
}

// tierOf names the kind of video (template, presenter, presenter premium) or the version kind.
func tierOf(v *ent.CreativeVersion) string {
	if k, _ := v.Metadata["video_kind"].(string); k != "" {
		return strings.ReplaceAll(k, "_", " ")
	}
	return strings.ReplaceAll(v.Kind, "_", " ")
}

// mainCurrency is the currency most metric rows use; the others are left out rather than added
// across currencies.
func mainCurrency(rows []*ent.AdMetrics) string {
	count := map[string]int{}
	best, n := "", 0
	for _, m := range rows {
		count[m.Currency]++
		if c := count[m.Currency]; c > n || (c == n && m.Currency < best) {
			best, n = m.Currency, c
		}
	}
	return best
}

func values(m map[string]*Group) []Group {
	out := make([]Group, 0, len(m))
	for _, g := range m {
		out = append(out, *g)
	}
	return out
}

// commas writes a whole amount with thousands separators (1,250).
func commas(v float64) string {
	n := int64(math.Round(v))
	s := fmt.Sprintf("%d", n)
	if n < 0 {
		return "-" + commas(-v)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
