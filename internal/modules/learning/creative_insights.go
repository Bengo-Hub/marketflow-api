package learning

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// Results per creative (drama-grade ads, Phase 4). Once a Studio ad runs as a paid ad, its live
// results are kept on its own version: 3 s view rate, hold, CTR and cost per result. They live in
// version metadata (metadata.insights, one entry per campaign it ran in), no new schema. The
// learning loop then picks the business's own winners from them and the writers see those first,
// before any competitor shape (marketingos market signals, marketflow-ai marketBlock).

// InsightsKey is the version metadata key of the results, keyed by campaign id.
const InsightsKey = "insights"

// CreativeInsights are one creative's lifetime results in one campaign.
type CreativeInsights struct {
	AdIDs         []string `json:"ad_ids"`
	Impressions   int64    `json:"impressions"`
	Clicks        int64    `json:"clicks"`
	Views3s       int64    `json:"views_3s"`
	ThruPlays     int64    `json:"thruplays"`
	Results       int64    `json:"results"`
	Spend         float64  `json:"spend"`
	Currency      string   `json:"currency,omitempty"`
	CTR           float64  `json:"ctr"`             // clicks per impression, 0 to 1
	View3sRate    float64  `json:"view_3s_rate"`    // 3 s views per impression, 0 to 1
	HoldRate      float64  `json:"hold_rate"`       // ThruPlays per 3 s view, 0 to 1
	CostPerResult float64  `json:"cost_per_result"` // 0 with no results
	// Paused is set when the budget optimiser paused this creative's ad as the loser of its boost
	// (an A/B of two hooks, or any boost with extra creatives).
	Paused    bool      `json:"paused,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AdNumbers are one Meta ad's lifetime numbers, as the insights job read them.
type AdNumbers struct {
	AdID                                         string
	Impressions, Clicks, Views3s, ThruPlays, Res int64
	Spend                                        float64
	Currency                                     string
}

// Sum adds the ads of one creative in one campaign and works out the rates.
func Sum(ads []AdNumbers, now time.Time) CreativeInsights {
	var c CreativeInsights
	for _, a := range ads {
		c.AdIDs = append(c.AdIDs, a.AdID)
		c.Impressions += a.Impressions
		c.Clicks += a.Clicks
		c.Views3s += a.Views3s
		c.ThruPlays += a.ThruPlays
		c.Results += a.Res
		c.Spend += a.Spend
		if c.Currency == "" {
			c.Currency = a.Currency
		}
	}
	sort.Strings(c.AdIDs)
	if c.Impressions > 0 {
		c.CTR = round4(float64(c.Clicks) / float64(c.Impressions))
		c.View3sRate = round4(float64(c.Views3s) / float64(c.Impressions))
	}
	if c.Views3s > 0 {
		c.HoldRate = round4(float64(c.ThruPlays) / float64(c.Views3s))
	}
	if c.Results > 0 {
		c.CostPerResult = round2(c.Spend / float64(c.Results))
	}
	c.Spend = round2(c.Spend)
	c.UpdatedAt = now.UTC()
	return c
}

func round4(f float64) float64 { return float64(int64(f*10000+0.5)) / 10000 }
func round2(f float64) float64 { return float64(int64(f*100+0.5)) / 100 }

// SaveCreativeInsights stores one campaign's results on a version with one atomic jsonb merge, so
// a concurrent metadata write keeps its own keys and other campaigns' entries stay.
func SaveCreativeInsights(ctx context.Context, db *ent.Client, tenantID, versionID, campaignID uuid.UUID, c CreativeInsights) error {
	entry, err := json.Marshal(map[string]any{campaignID.String(): c})
	if err != nil {
		return err
	}
	col := creativeversion.FieldMetadata
	value := entsql.ExprFunc(func(b *entsql.Builder) {
		b.WriteString("jsonb_set(COALESCE(" + col + ", '{}'::jsonb), '{" + InsightsKey + "}', COALESCE(" + col + "->'" + InsightsKey + "', '{}'::jsonb) || ")
		b.Arg(string(entry))
		b.WriteString("::jsonb, true)")
	})
	_, err = db.CreativeVersion.Update().
		Where(creativeversion.ID(versionID), creativeversion.TenantID(tenantID)).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(col, value) }).
		Save(ctx)
	return err
}

// MarkPaused records that the optimiser paused this creative's ad in a campaign.
func MarkPaused(ctx context.Context, db *ent.Client, tenantID, versionID, campaignID uuid.UUID) error {
	v, err := db.CreativeVersion.Query().Where(creativeversion.ID(versionID), creativeversion.TenantID(tenantID)).Only(ctx)
	if err != nil {
		return err
	}
	c, _ := VersionInsights(v.Metadata)[campaignID.String()]
	c.Paused = true
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = time.Now().UTC()
	}
	return SaveCreativeInsights(ctx, db, tenantID, versionID, campaignID, c)
}

// VersionInsights reads a version's results by campaign id.
func VersionInsights(meta map[string]any) map[string]CreativeInsights {
	out := map[string]CreativeInsights{}
	raw, ok := meta[InsightsKey]
	if !ok {
		return out
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

// Total adds a version's results across its campaigns.
func Total(byCampaign map[string]CreativeInsights) CreativeInsights {
	list := make([]CreativeInsights, 0, len(byCampaign))
	for _, c := range byCampaign {
		list = append(list, c)
	}
	return AddUp(list)
}

// AddUp adds results together in one currency, the one most was spent in, and works out the rates
// again. Results without a currency count with any.
func AddUp(list []CreativeInsights) CreativeInsights {
	spent := map[string]float64{}
	currency := ""
	for _, c := range list {
		if c.Currency == "" {
			continue
		}
		spent[c.Currency] += c.Spend
		if s := spent[c.Currency]; currency == "" || s > spent[currency] || (s == spent[currency] && c.Currency < currency) {
			currency = c.Currency
		}
	}
	var ads []AdNumbers
	paused := false
	for _, c := range list {
		if c.Currency != "" && c.Currency != currency {
			continue
		}
		paused = paused || c.Paused
		ads = append(ads, AdNumbers{Impressions: c.Impressions, Clicks: c.Clicks, Views3s: c.Views3s,
			ThruPlays: c.ThruPlays, Res: c.Results, Spend: c.Spend, Currency: currency})
	}
	t := Sum(ads, time.Time{})
	t.AdIDs, t.Paused = nil, paused
	return t
}

// Winner judging: an ad needs enough impressions before its rates mean anything; at most
// maxWinners are kept.
const (
	MinWinnerImpressions = 1000
	maxWinners           = 3
)

// Winner is one of the business's own ads that worked.
type Winner struct {
	Hook string
	CreativeInsights
}

// rank orders winners: results at the lowest cost first, then the ads without results by how many
// viewers they held (3 s view rate times hold).
func rankWinners(list []Winner) []Winner {
	var out []Winner
	for _, w := range list {
		if w.Impressions >= MinWinnerImpressions && w.Hook != "" && !w.Paused {
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Results > 0) != (b.Results > 0) {
			return a.Results > 0
		}
		if a.Results > 0 && a.CostPerResult != b.CostPerResult {
			return a.CostPerResult < b.CostPerResult
		}
		return a.View3sRate*max(a.HoldRate, 0.01) > b.View3sRate*max(b.HoldRate, 0.01)
	})
	if len(out) > maxWinners {
		out = out[:maxWinners]
	}
	return out
}

// WinnerLine writes one winner for the writer: the hook and its numbers.
func WinnerLine(w Winner) string {
	parts := []string{fmt.Sprintf("hook %q", w.Hook)}
	if w.View3sRate > 0 {
		parts = append(parts, fmt.Sprintf("3 s view rate %s", pct(w.View3sRate)))
	}
	if w.HoldRate > 0 {
		parts = append(parts, fmt.Sprintf("hold %s", pct(w.HoldRate)))
	}
	if w.CTR > 0 {
		parts = append(parts, fmt.Sprintf("CTR %s", pct(w.CTR)))
	}
	if w.Results > 0 {
		parts = append(parts, fmt.Sprintf("%d results at %s each", w.Results, strings.TrimSpace(w.Currency+" "+commas(w.CostPerResult))))
	}
	return strings.Join(parts, ", ")
}

// Percent writes a rate of 0 to 1 as "31%" or "1.9%".
func Percent(f float64) string { return pct(f) }

// Money writes an amount with its currency: whole with thousands separators ("KES 1,250"), with
// cents when small ("USD 0.45").
func Money(currency string, v float64) string {
	s := commas(v)
	if v < 10 && v != float64(int64(v)) {
		s = fmt.Sprintf("%.2f", v)
	}
	return strings.TrimSpace(currency + " " + s)
}

func pct(f float64) string {
	s := fmt.Sprintf("%.1f", f*100)
	return strings.TrimSuffix(s, ".0") + "%"
}

// OwnWinners reads the tenant's versions that carry results and returns the winner lines, best
// first. It reads at most maxMetricRows versions.
func OwnWinners(ctx context.Context, db *ent.Client, tenantID uuid.UUID, since time.Time) ([]string, error) {
	versions, err := insightVersions(ctx, db, tenantID, since)
	if err != nil {
		return nil, err
	}
	list := make([]Winner, 0, len(versions))
	for _, v := range versions {
		t := Total(VersionInsights(v.Metadata))
		list = append(list, Winner{Hook: hookOf(v), CreativeInsights: t})
	}
	ranked := rankWinners(list)
	out := make([]string, 0, len(ranked))
	for _, w := range ranked {
		out = append(out, WinnerLine(w))
	}
	return out, nil
}
