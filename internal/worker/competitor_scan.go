package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// CompetitorScan runs each tenant's competitor ad scan once a week (Sprint 24). marketflow-ai does
// the searching inside SerpApi's free quota; the winners land in Tenant.metadata.competitor_scan
// for the settings page and the Ads Specialist. Results are public ad data, never tenant PII.
type CompetitorScan struct {
	db     *ent.Client
	http   *http.Client
	aiURL  string
	aiKey  string
	logger *zap.Logger
	claim  func(ctx context.Context, key string, ttl time.Duration) bool
	now    func() time.Time
	// feed carries the week's findings into the complaint report, the "Market research"
	// knowledge entry and the brand suggestions (marketingos/research_feed.go); nil skips it.
	feed *marketingos.ResearchFeed
	// onChange runs after a business's research is saved; nil does nothing.
	onChange func(ctx context.Context, tenantID uuid.UUID)
}

// feedBudget bounds the research feed after one tenant's scan.
const feedBudget = 3 * time.Minute

func NewCompetitorScan(db *ent.Client, aiURL, aiKey string, logger *zap.Logger) *CompetitorScan {
	return &CompetitorScan{db: db, http: reqid.Client(3 * time.Minute), aiURL: strings.TrimSuffix(aiURL, "/"), aiKey: aiKey,
		logger: logger.Named("competitor-scan"), claim: sharedcache.ClaimOnce, now: time.Now,
		feed: marketingos.NewResearchFeed(db, marketingos.NewResearchAI(aiURL, aiKey), marketingos.NewComplaintFinder(aiURL, aiKey), logger)}
}

// Run checks every 6 hours; each tenant is scanned once per ISO week (the claim key), so a
// restart or a second pod never scans twice.
func (c *CompetitorScan) Run(ctx context.Context) {
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	for {
		c.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// scanPage bounds each read of tenants; the tick walks every page in id order.
const scanPage = 200

func (c *CompetitorScan) tick(ctx context.Context) {
	year, week := c.now().UTC().ISOWeek()
	var after uuid.UUID
	for {
		q := c.db.Tenant.Query().
			Where(func(s *entsql.Selector) {
				// Forever tenants scan the shared competitors while their own list is empty.
				s.Where(entsql.ExprP("(jsonb_array_length(COALESCE(" + s.C(tenant.FieldMetadata) + "->'" + marketingos.CompetitorsKey + "', '[]'::jsonb)) > 0 OR lower(" + s.C(tenant.FieldBusinessType) + ") = '" + flp.BusinessType + "')"))
			}).
			Order(ent.Asc(tenant.FieldID)).Limit(scanPage)
		if after != uuid.Nil {
			q = q.Where(tenant.IDGT(after))
		}
		rows, err := q.All(ctx)
		if err != nil {
			c.logger.Warn("load tenants with competitors", zap.Error(err))
			return
		}
		for _, t := range rows {
			key := fmt.Sprintf("marketflow:competitor-scan:%s:%d-%02d", t.ID, year, week)
			if !c.claim(ctx, key, 8*24*time.Hour) {
				continue
			}
			if poolUsed, err := c.scan(ctx, t); err != nil {
				c.logger.Warn("competitor scan", zap.String("tenant", t.ID.String()), zap.Error(err))
			} else if poolUsed {
				return // the platform's month is used; nobody else gets searches this tick
			}
		}
		if len(rows) < scanPage {
			return
		}
		after = rows[len(rows)-1].ID
	}
}

type scanResult struct {
	Results []struct {
		Query string   `json:"query"`
		Ads   []scanAd `json:"ads"`
		Error string   `json:"error"`
		// Domain is the website searched for a plain name; Region where the ads were found
		// ("anywhere" when Kenya had none).
		Domain string `json:"domain"`
		Region string `json:"region"`
	} `json:"results"`
	QuotaUsed bool `json:"quota_used"`
	ShareUsed bool `json:"share_used"`
	// Summary is marketflow-ai's brief of the tagged winners for the Ads Specialist.
	Summary string `json:"summary"`
}

// scanAd is one winner as stored. Tags are the decide labels marketflow-ai put on a top winner;
// the ad's words never come back.
type scanAd struct {
	CreativeID   string         `json:"ad_creative_id,omitempty"`
	Advertiser   string         `json:"advertiser"`
	Format       string         `json:"format"`
	DaysShown    int            `json:"total_days_shown"`
	StillRunning bool           `json:"still_running"`
	Score        float64        `json:"score"`
	DetailsLink  string         `json:"details_link"`
	Tags         map[string]any `json:"tags,omitempty"`
}

func (c *CompetitorScan) scan(ctx context.Context, t *ent.Tenant) (bool, error) {
	// A Forever tenant with no list of its own scans the shared Forever competitors.
	meta := marketingos.EffectiveMeta(t)
	var queries []string
	if list, ok := meta[marketingos.CompetitorsKey].([]any); ok {
		for _, q := range list {
			if s, ok := q.(string); ok && s != "" {
				queries = append(queries, s)
			}
		}
	}
	if len(queries) == 0 {
		return false, nil
	}
	// brand is the tenant's own positioning, audience and offers, for the winners' relevance tag.
	// domains are the websites the owner confirmed or corrected per competitor name (research
	// page); marketflow-ai searches those instead of looking the name up.
	domains, _ := meta[competitorDomainsKey].(map[string]any)
	body, _ := json.Marshal(map[string]any{"tenant_id": t.ID.String(), "queries": queries, "brand": marketingos.ScanBrand(meta), "domains": domains})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.aiURL+"/api/v1/internal/adintel/scan", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.aiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("adintel scan: status %d", resp.StatusCode)
	}
	var out scanResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, err
	}
	summary := mergeScan(t.Metadata, queries, out, c.now().UTC())
	patch, _ := json.Marshal(map[string]any{"competitor_scan": summary})
	value := entsql.ExprFunc(func(bd *entsql.Builder) {
		bd.WriteString("(COALESCE(" + tenant.FieldMetadata + ", '{}'::jsonb) || ")
		bd.Arg(string(patch))
		bd.WriteString("::jsonb)")
	})
	_, err = c.db.Tenant.Update().Where(tenant.IDEQ(t.ID)).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(tenant.FieldMetadata, value) }).Save(ctx)
	if err == nil && c.feed != nil {
		// Never fails the scan: the feed logs its own trouble and falls back to text checks.
		fctx, cancel := context.WithTimeout(ctx, feedBudget)
		c.feed.Run(fctx, t.ID)
		cancel()
	}
	if err == nil && c.onChange != nil {
		c.onChange(ctx, t.ID) // the day's ideas are written again from the new research
	}
	return out.QuotaUsed, err
}

// WithChangeHook sets what runs after a business's research is saved (todayprompts.Invalidate).
func (c *CompetitorScan) WithChangeHook(f func(ctx context.Context, tenantID uuid.UUID)) *CompetitorScan {
	c.onChange = f
	return c
}

// competitorDomainsKey is tenant metadata {name: domain}: websites the owner confirmed or corrected.
const competitorDomainsKey = "competitor_domains"

// withWhere records the searched website and region on a competitor's entry when known.
func withWhere(m map[string]any, domain, region string) map[string]any {
	if domain != "" {
		m["domain"] = domain
	}
	if region != "" {
		m["region"] = region
	}
	return m
}

// mergeScan keeps a small summary, the top 5 winners per competitor, in the tenant's list order.
// A competitor searched this week gets its fresh winners. One that was not searched (the month's
// pool or share ran out) or whose search failed keeps its earlier winners and the time they were
// read, so a short week never wipes what was learned. Competitors removed from the list drop out.
//
// Tags: a fresh winner marketflow-ai did not tag this week (its details budget was used) keeps the
// tags it had before, matched by creative id. The summary is replaced only by a new one.
func mergeScan(meta map[string]any, queries []string, out scanResult, now time.Time) map[string]any {
	stamp := now.Format(time.RFC3339)
	earlier := map[string]map[string]any{}
	earlierTags := map[string]map[string]any{}
	prevSummary := ""
	if prev, ok := meta["competitor_scan"].(map[string]any); ok {
		prevSummary, _ = prev["summary"].(string)
		if list, ok := prev["competitors"].([]any); ok {
			for _, e := range list {
				if m, ok := e.(map[string]any); ok {
					if q, _ := m["query"].(string); q != "" {
						earlier[strings.ToLower(q)] = m
					}
					winners, _ := m["winners"].([]any)
					for _, w := range winners {
						wm, _ := w.(map[string]any)
						id, _ := wm["ad_creative_id"].(string)
						if tags, ok := wm["tags"].(map[string]any); ok && id != "" && len(tags) > 0 {
							earlierTags[id] = tags
						}
					}
				}
			}
		}
	}
	fresh := map[string]int{}
	for i, r := range out.Results {
		fresh[strings.ToLower(r.Query)] = i
	}
	per := make([]map[string]any, 0, len(queries))
	for _, q := range queries {
		old := earlier[strings.ToLower(q)]
		i, searched := fresh[strings.ToLower(q)]
		switch {
		case searched && out.Results[i].Error == "":
			ads := out.Results[i].Ads
			if len(ads) > 5 {
				ads = ads[:5]
			}
			for j := range ads {
				if len(ads[j].Tags) == 0 && ads[j].CreativeID != "" {
					ads[j].Tags = earlierTags[ads[j].CreativeID]
				}
			}
			per = append(per, withWhere(map[string]any{"query": q, "winners": ads, "read_at": stamp}, out.Results[i].Domain, out.Results[i].Region))
		case old != nil:
			kept := map[string]any{"query": q, "winners": old["winners"], "read_at": old["read_at"]}
			for _, k := range []string{"domain", "region"} {
				if v, ok := old[k]; ok {
					kept[k] = v
				}
			}
			if searched {
				kept["error"] = out.Results[i].Error
				withWhere(kept, out.Results[i].Domain, "")
			}
			per = append(per, kept)
		case searched:
			per = append(per, withWhere(map[string]any{"query": q, "winners": []any{}, "error": out.Results[i].Error}, out.Results[i].Domain, ""))
		default:
			per = append(per, map[string]any{"query": q, "winners": []any{}, "pending": true})
		}
	}
	summary := strings.TrimSpace(out.Summary)
	if summary == "" {
		summary = prevSummary
	}
	result := map[string]any{"scanned_at": stamp, "quota_used": out.QuotaUsed, "share_used": out.ShareUsed, "competitors": per}
	if summary != "" {
		result["summary"] = summary
	}
	return result
}
