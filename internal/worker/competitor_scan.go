package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// CompetitorScan keeps each tenant's competitor ad research fresh (Sprint 24, reworked in Sprint
// 30). marketflow-ai does the searching inside SerpApi's free quota; the winners land in
// Tenant.metadata.competitor_scan (marketingos.Scan) for the research page and the writers. Results
// are public ad data, never tenant PII.
//
// Until 2026-12-29 the whole list was sent once a week in its own order, with up to two searches
// for each name and five searches a month, so the first names used the month up and the others were
// never read. Now only the competitors that are due go out, the longest unread first, one search
// each.
type CompetitorScan struct {
	db     *ent.Client
	http   *http.Client
	aiURL  string
	aiKey  string
	logger *zap.Logger
	claim  func(ctx context.Context, key string, ttl time.Duration) bool
	now    func() time.Time
	// feed carries the findings into the complaint report, the "Market research" knowledge entry
	// and the brand suggestions (marketingos/research_feed.go); nil skips it.
	feed *marketingos.ResearchFeed
	// onChange runs after a business's research is saved; nil does nothing.
	onChange func(ctx context.Context, tenantID uuid.UUID)
}

// ScanRereadKey is the service config of how long a competitor's ads are kept before they are
// searched again (a duration, 7 to 60 days, two weeks by default).
const ScanRereadKey = "research.scan.reread"

const (
	// feedBudget bounds the research feed after one tenant's scan.
	feedBudget = 3 * time.Minute

	scanTick = 6 * time.Hour
	// scanLease keeps a second pod or a restart from scanning a business that is being scanned.
	scanLease = time.Hour
	// scanGap is the least time between two scans of a business with competitors due.
	scanGap = 23 * time.Hour
	// scanWeek is when a business's research is gone over again even with no competitor due, so
	// its complaint report and knowledge entry keep up.
	scanWeek = 7 * 24 * time.Hour

	defaultReread = 14 * 24 * time.Hour
	// maxAsks is what one scan sends; marketflow-ai takes no more.
	maxAsks = 10

	// scanRetryKey is tenant metadata {tries, next} after a failed scan, gone after a good one.
	scanRetryKey   = "competitor_scan_retry"
	scanRetryFirst = 6 * time.Hour
	scanRetryMost  = 48 * time.Hour
)

func NewCompetitorScan(db *ent.Client, aiURL, aiKey string, logger *zap.Logger) *CompetitorScan {
	return &CompetitorScan{db: db, http: reqid.Client(3 * time.Minute), aiURL: strings.TrimSuffix(aiURL, "/"), aiKey: aiKey,
		logger: logger.Named("competitor-scan"), claim: sharedcache.ClaimOnce, now: time.Now,
		feed: marketingos.NewResearchFeed(db, marketingos.NewResearchAI(aiURL, aiKey), marketingos.NewComplaintFinder(aiURL, aiKey), logger)}
}

// WithChangeHook sets what runs after a business's research is saved (todayprompts.Invalidate).
func (c *CompetitorScan) WithChangeHook(f func(ctx context.Context, tenantID uuid.UUID)) *CompetitorScan {
	c.onChange = f
	return c
}

// Run checks every 6 hours which businesses have research due.
func (c *CompetitorScan) Run(ctx context.Context) {
	t := time.NewTicker(scanTick)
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

// tick visits every business with competitors, or only the ones the filters leave (the tests).
func (c *CompetitorScan) tick(ctx context.Context, only ...predicate.Tenant) {
	var after uuid.UUID
	for {
		q := c.db.Tenant.Query().Where(only...).
			Where(func(s *entsql.Selector) {
				// Forever tenants scan the shared competitors while their own list is empty. A list
				// stored as anything but an array counts as empty instead of failing every tenant.
				list := s.C(tenant.FieldMetadata) + "->'" + marketingos.CompetitorsKey + "'"
				s.Where(entsql.ExprP("(CASE WHEN jsonb_typeof(" + list + ") = 'array' THEN jsonb_array_length(" + list + ") > 0 ELSE false END OR lower(" + s.C(tenant.FieldBusinessType) + ") = '" + flp.BusinessType + "')"))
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
			if ctx.Err() != nil {
				return
			}
			if poolUsed := c.visit(ctx, t); poolUsed {
				return // the platform's month is used; nobody else gets searches this tick
			}
		}
		if len(rows) < scanPage {
			return
		}
		after = rows[len(rows)-1].ID
	}
}

// visit scans one business when its research is due, and puts a failed scan off for longer each
// time. poolUsed means the platform has no searches left this month.
func (c *CompetitorScan) visit(ctx context.Context, t *ent.Tenant) (poolUsed bool) {
	// A Forever tenant with no list of its own scans the shared Forever competitors.
	meta := marketingos.EffectiveMeta(t)
	queries := marketingos.Competitors(meta)
	if len(queries) == 0 {
		return false
	}
	now := c.now().UTC()
	prev := marketingos.ReadScan(t.Metadata)
	asks := dueAsks(prev, queries, svcconfig.Duration(ctx, c.db, t.ID, ScanRereadKey, defaultReread, 7*24*time.Hour, 60*24*time.Hour), now)
	retry := readScanRetry(t.Metadata)
	if !scanReady(prev, len(asks), now) || now.Before(retry.nextAt()) ||
		!c.claim(ctx, "marketflow:competitor-scan:"+t.ID.String(), scanLease) {
		return false
	}
	poolUsed, err := c.scan(ctx, t, meta, prev, queries, asks)
	if err == nil {
		return poolUsed
	}
	c.logger.Warn("competitor scan", zap.String("tenant", t.ID.String()), zap.Int("try", retry.Tries+1), zap.Error(err))
	if ctx.Err() != nil {
		return false // stopped by a restart, not by the scan
	}
	if err := metastore.SetKeys(ctx, c.db, t.ID, map[string]any{scanRetryKey: retry.after(now)}); err != nil {
		c.logger.Warn("competitor scan retry", zap.String("tenant", t.ID.String()), zap.Error(err))
	}
	return false
}

// scanRetry is when a failed scan may run again.
type scanRetry struct {
	Tries int    `json:"tries"`
	Next  string `json:"next"`
}

func readScanRetry(meta map[string]any) scanRetry {
	var r scanRetry
	if raw, ok := meta[scanRetryKey]; ok {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &r)
	}
	return r
}

func (r scanRetry) nextAt() time.Time {
	t, _ := time.Parse(time.RFC3339, r.Next)
	return t
}

// after is the state after one more failure: 6 hours, then twice as long each time, 48 at most.
func (r scanRetry) after(now time.Time) scanRetry {
	wait := scanRetryFirst
	for i := 0; i < r.Tries && wait < scanRetryMost; i++ {
		wait *= 2
	}
	return scanRetry{Tries: r.Tries + 1, Next: now.Add(min(wait, scanRetryMost)).Format(time.RFC3339)}
}

// scanReady reports whether a business is due for a scan with that many competitors due. With the
// month's searches used it waits for the next month, or for the weekly round.
func scanReady(prev marketingos.Scan, due int, now time.Time) bool {
	last := prev.At()
	age := now.Sub(last)
	switch {
	case last.IsZero() || age >= scanWeek:
		return true
	case due == 0:
		return false
	case prev.ShareUsed || prev.QuotaUsed:
		return now.UTC().Format("2006-01") != last.UTC().Format("2006-01")
	}
	return age >= scanGap
}

// scanAsk is one search to make: the competitor, and where when it is not the business's own
// country.
type scanAsk struct{ Query, Region string }

// dueAsks picks the competitors to search now, never read ones first, then the longest unread. A
// competitor with no ads in the business's country is looked for everywhere next, and one with ads
// abroad stays there. One with no ads anywhere is tried half as often, at home again.
func dueAsks(prev marketingos.Scan, queries []string, reread time.Duration, now time.Time) []scanAsk {
	known := make(map[string]marketingos.ScanCompetitor, len(prev.Competitors))
	for _, c := range prev.Competitors {
		known[strings.ToLower(c.Query)] = c
	}
	type item struct {
		ask  scanAsk
		read time.Time
	}
	var due []item
	for _, q := range queries {
		c := known[strings.ToLower(q)]
		it := item{ask: scanAsk{Query: q}, read: c.Read()}
		wait := reread
		if none := len(c.Winners) == 0; it.read.IsZero() {
			wait = 0
		} else if none && c.Region != marketingos.RegionAnywhere {
			it.ask.Region, wait = marketingos.RegionAnywhere, 0
		} else if none {
			wait = 2 * reread
		} else if c.Region == marketingos.RegionAnywhere {
			it.ask.Region = marketingos.RegionAnywhere
		}
		if now.Sub(it.read) >= wait {
			due = append(due, it)
		}
	}
	sort.SliceStable(due, func(i, j int) bool { return due[i].read.Before(due[j].read) })
	if len(due) > maxAsks {
		due = due[:maxAsks]
	}
	out := make([]scanAsk, len(due))
	for i, d := range due {
		out[i] = d.ask
	}
	return out
}

type scanResult struct {
	Results []struct {
		Query string                   `json:"query"`
		Ads   []marketingos.ScanWinner `json:"ads"`
		Error string                   `json:"error"`
		// Domain is the website searched for a plain name; Region where it was searched.
		Domain string `json:"domain"`
		Region string `json:"region"`
	} `json:"results"`
	QuotaUsed bool `json:"quota_used"`
	ShareUsed bool `json:"share_used"`
	// Summary is marketflow-ai's brief of the tagged winners for the Ads Specialist.
	Summary string `json:"summary"`
}

// scan makes the searches and saves what they found next to what was known. With nothing to ask it
// only goes over the research again (scanWeek).
func (c *CompetitorScan) scan(ctx context.Context, t *ent.Tenant, meta map[string]any, prev marketingos.Scan, queries []string, asks []scanAsk) (bool, error) {
	var out scanResult
	if len(asks) > 0 {
		var err error
		if out, err = c.search(ctx, t, meta, len(queries), asks); err != nil {
			return false, err
		}
	}
	err := metastore.SetKeys(ctx, c.db, t.ID, map[string]any{
		marketingos.CompetitorScanKey: mergeScan(prev, queries, out, c.now().UTC()), scanRetryKey: nil})
	if err != nil {
		return out.QuotaUsed, err
	}
	if c.feed != nil {
		// Never fails the scan: the feed logs its own trouble and falls back to text checks.
		fctx, cancel := context.WithTimeout(ctx, feedBudget)
		c.feed.Run(fctx, t.ID)
		cancel()
	}
	if c.onChange != nil {
		c.onChange(ctx, t.ID) // the day's ideas are written again from the new research
	}
	return out.QuotaUsed, nil
}

// search asks marketflow-ai for the due competitors' ads.
func (c *CompetitorScan) search(ctx context.Context, t *ent.Tenant, meta map[string]any, competitors int, asks []scanAsk) (scanResult, error) {
	var out scanResult
	names := make([]string, len(asks))
	regions := map[string]string{}
	for i, a := range asks {
		names[i] = a.Query
		if a.Region != "" {
			regions[a.Query] = a.Region
		}
	}
	country := ""
	if t.Country != nil {
		country = strings.TrimSpace(*t.Country)
	}
	// brand is the tenant's own positioning, audience and offers, for the winners' relevance tag.
	// domains are the websites the owner confirmed or corrected per competitor name (research
	// page); marketflow-ai searches those instead of looking the name up. competitors is the whole
	// list's length, which sizes the business's monthly share.
	domains, _ := meta[marketingos.CompetitorDomainsKey].(map[string]any)
	body, _ := json.Marshal(map[string]any{"tenant_id": t.ID.String(), "queries": names, "country": country, "regions": regions,
		"competitors": competitors, "brand": marketingos.ScanBrand(meta), "domains": domains})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.aiURL+"/api/v1/internal/adintel/scan", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.aiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("adintel scan: status %d", resp.StatusCode)
	}
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// maxKeptWinners is how many winners are kept for each competitor.
const maxKeptWinners = 5

// mergeScan keeps a small summary, the top winners per competitor, in the tenant's list order. A
// competitor searched now gets its fresh winners. One that was not searched (not due, or the
// month's pool or share ran out) or whose search failed keeps its earlier winners and the time they
// were read, so a short round never wipes what was learned. Competitors removed from the list drop
// out.
//
// Tags: a fresh winner marketflow-ai did not tag this time (its details budget was used) keeps the
// tags it had before, matched by creative id. The summary is replaced only by a new one.
func mergeScan(prev marketingos.Scan, queries []string, out scanResult, now time.Time) marketingos.Scan {
	stamp := now.Format(time.RFC3339)
	earlier := map[string]marketingos.ScanCompetitor{}
	tags := map[string]*marketingos.WinnerTags{}
	for _, c := range prev.Competitors {
		earlier[strings.ToLower(c.Query)] = c
		for _, w := range c.Winners {
			if w.CreativeID != "" && w.Tags != nil {
				tags[w.CreativeID] = w.Tags
			}
		}
	}
	fresh := map[string]int{}
	for i, r := range out.Results {
		fresh[strings.ToLower(r.Query)] = i
	}
	next := marketingos.Scan{ScannedAt: stamp, QuotaUsed: out.QuotaUsed, ShareUsed: out.ShareUsed,
		Summary: strings.TrimSpace(out.Summary), Competitors: make([]marketingos.ScanCompetitor, 0, len(queries))}
	if next.Summary == "" {
		next.Summary = prev.Summary
	}
	for _, q := range queries {
		c, known := earlier[strings.ToLower(q)]
		i, searched := fresh[strings.ToLower(q)]
		c.Query, c.Error = q, ""
		if c.Winners == nil {
			c.Winners = []marketingos.ScanWinner{}
		}
		if searched {
			r := out.Results[i]
			c.Pending = false
			if r.Domain != "" {
				c.Domain = r.Domain
			}
			if r.Error != "" {
				c.Error = r.Error
			} else {
				c.ReadAt, c.Region, c.Domain = stamp, r.Region, r.Domain
				c.Winners = append([]marketingos.ScanWinner{}, r.Ads[:min(len(r.Ads), maxKeptWinners)]...)
				for j := range c.Winners {
					if w := &c.Winners[j]; w.Tags == nil && w.CreativeID != "" {
						w.Tags = tags[w.CreativeID]
					}
				}
			}
		} else if !known {
			c.Pending = true
		}
		next.Competitors = append(next.Competitors, c)
	}
	return next
}
