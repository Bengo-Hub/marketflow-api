package marketingos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/knowledge"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// The research feed (plan item 86, steps 3 to 5; owner 2026-11-29): after each weekly competitor
// scan, the findings refresh the complaint report, the business's "Market research" knowledge
// entry and its brand context suggestions. New findings are compared with what is kept, first by
// normalised text in code and then for meaning on marketflow-ai's free model class; only what is
// new is written, so an unchanged week writes nothing. Every model call falls back to the text
// check alone, and no step can fail or hold up the scan.
//
// Facts are built in code from the scan's shapes and fixed labels and the complaint themes' fixed
// descriptions. A competitor's ad wording, name or a reviewer's words never reach them.

// Service config keys (platform row, tenant override).
const (
	// ResearchKBEnabledKey "off" stops the knowledge entry; on by default.
	ResearchKBEnabledKey = "research.kb_enabled"
	// ResearchKBMaxFactsKey bounds the entry's facts (default 30, 5 to 100); the oldest go first.
	ResearchKBMaxFactsKey = "research.kb_max_facts"
	// ResearchSuggestionsMaxKey is the most open brand suggestions (default 10, 0 turns them off, at most 20).
	ResearchSuggestionsMaxKey = "research.suggestions_max"
	// ResearchComplaintsRefreshKey is how old the complaint report may get before the weekly job
	// refreshes it (default 168h, 24h to 90 days); "off" stops the refresh.
	ResearchComplaintsRefreshKey = "research.complaints_refresh"
)

// Defaults and bounds of the feed.
const (
	defaultKBMaxFacts       = 30
	defaultSuggestionsMax   = 10
	maxSuggestionsCap       = 20
	maxClosedSuggestions    = 50
	defaultComplaintsMaxAge = 7 * 24 * time.Hour
	maxComplaintFacts       = 3

	// ResearchSource marks the knowledge entry the feed owns (metadata.source).
	ResearchSource   = "market_research"
	researchSourceID = "weekly"
	// ResearchEntryTitle is the entry's title.
	ResearchEntryTitle = "Market research"
	researchEntryIntro = "What the weekly market research found in public competitor ads and reviews of similar businesses (shapes and themes only)."
)

// ResearchFact is one fact of the knowledge entry. Key names the slot it fills ("format",
// "hook", "complaint:slow_service"), so a changed finding replaces its slot instead of piling up.
type ResearchFact struct {
	Key  string `json:"key"`
	Text string `json:"text"`
	At   string `json:"at,omitempty"`
}

// ResearchAI is marketflow-ai's free-class meaning check and suggestion writer. ok is false when
// no model answered; the feed then keeps its own text check alone.
type ResearchAI interface {
	NewFacts(ctx context.Context, tenantID uuid.UUID, existing, candidates []string) (keep []int, ok bool)
	SuggestBrand(ctx context.Context, tenantID uuid.UUID, brief map[string]any, facts, earlier []string, max int) ([]BrandSuggestion, bool)
}

// ResearchFeed runs the three steps for one tenant.
type ResearchFeed struct {
	db         *ent.Client
	ai         ResearchAI      // nil skips the meaning check and the suggestions
	complaints ComplaintFinder // nil skips the complaint refresh
	logger     *zap.Logger
	now        func() time.Time
}

// NewResearchFeed builds the feed; ai and complaints may be nil.
func NewResearchFeed(db *ent.Client, ai ResearchAI, complaints ComplaintFinder, logger *zap.Logger) *ResearchFeed {
	return &ResearchFeed{db: db, ai: ai, complaints: complaints, logger: logger.Named("research-feed"), now: time.Now}
}

// Run refreshes the complaint report when due, then the knowledge entry and the suggestions.
// Errors are logged, never returned: the scan has already stored its winners.
func (f *ResearchFeed) Run(ctx context.Context, tenantID uuid.UUID) {
	if f == nil {
		return
	}
	log := f.logger.With(zap.String("tenant", tenantID.String()))
	defer func() {
		if r := recover(); r != nil {
			log.Error("research feed panicked", zap.Any("panic", r))
		}
	}()
	if err := f.refreshComplaints(ctx, tenantID); err != nil {
		log.Warn("complaint refresh", zap.Error(err))
	}
	t, err := f.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		log.Warn("load tenant", zap.Error(err))
		return
	}
	facts := ResearchFacts(t.Metadata)
	if !strings.EqualFold(svcconfig.Value(ctx, f.db, tenantID, ResearchKBEnabledKey), "off") {
		if n, err := f.upsertKB(ctx, tenantID, facts); err != nil {
			log.Warn("market research entry", zap.Error(err))
		} else if n > 0 {
			log.Info("market research entry updated", zap.Int("new_facts", n))
		}
	}
	if n, err := f.suggest(ctx, t, facts); err != nil {
		log.Warn("brand suggestions", zap.Error(err))
	} else if n > 0 {
		log.Info("brand suggestions added", zap.Int("count", n))
	}
}

// ---- facts ---------------------------------------------------------------------------------

// ResearchFacts builds this week's facts from the scan and the complaint report. The wording is
// fixed and holds no counts that move week to week, so an unchanged market gives the same text.
func ResearchFacts(meta map[string]any) []ResearchFact {
	var out []ResearchFact
	var winners []map[string]any
	if scan, ok := meta[CompetitorScanKey].(map[string]any); ok {
		list, _ := scan["competitors"].([]any)
		for _, e := range list {
			c, _ := e.(map[string]any)
			ws, _ := c["winners"].([]any)
			for _, w := range ws {
				if m, ok := w.(map[string]any); ok {
					winners = append(winners, m)
				}
			}
		}
	}
	if len(winners) > 0 {
		formats := map[string]int{}
		hooks, angles, offers := map[string]int{}, map[string]int{}, map[string]int{}
		longest, running := 0, false
		for _, w := range winners {
			if f := strings.ToLower(strings.TrimSpace(str(w["format"]))); validTag(f) != "" {
				formats[f]++
			}
			if d, _ := w["total_days_shown"].(float64); int(d) > longest {
				longest = int(d)
			}
			if r, _ := w["still_running"].(bool); r {
				running = true
			}
			if t := readWinnerTags(w["tags"]); t != nil {
				count(hooks, t.HookType)
				count(angles, t.Angle)
				count(offers, t.OfferType)
			}
		}
		if f := top(formats); f != "" {
			out = append(out, ResearchFact{Key: "format", Text: fmt.Sprintf("Most competitor ads that ran longest are %s ads.", f)})
		}
		if b := runBucket(longest); b != "" {
			text := "The longest-running competitor ads have run for " + b + "."
			if running {
				text = "The longest-running competitor ads have run for " + b + " and some are still running."
			}
			out = append(out, ResearchFact{Key: "run_length", Text: text})
		}
		for _, p := range []struct {
			key, label string
			m          map[string]int
		}{{"hook", "hook", hooks}, {"angle", "angle", angles}, {"offer", "offer", offers}} {
			if v := top(p.m); v != "" {
				out = append(out, ResearchFact{Key: p.key, Text: fmt.Sprintf("The commonest %s in long-running competitor ads: %s.", p.label, strings.ReplaceAll(v, "_", " "))})
			}
		}
	}
	for _, th := range complaintThemes(meta) {
		out = append(out, ResearchFact{Key: "complaint:" + th.Key, Text: "Customers of similar businesses complain about " + th.Description + "."})
	}
	return out
}

type storedTheme struct {
	Key         string `json:"key"`
	Description string `json:"description"`
	Count       int    `json:"count"`
}

// complaintThemes are the report's top themes with complaints, "other" left out.
func complaintThemes(meta map[string]any) []storedTheme {
	ms := readMarketSuggestions(meta)
	if ms == nil || len(ms.Themes) == 0 {
		return nil
	}
	var themes []storedTheme
	if json.Unmarshal(ms.Themes, &themes) != nil {
		return nil
	}
	out := themes[:0]
	for _, t := range themes {
		t.Key = validTag(strings.TrimSpace(t.Key))
		t.Description = strings.TrimSpace(t.Description)
		if t.Key == "" || t.Key == "other" || t.Count <= 0 || t.Description == "" || len([]rune(t.Description)) > 120 {
			continue
		}
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	if len(out) > maxComplaintFacts {
		out = out[:maxComplaintFacts]
	}
	return out
}

func count(m map[string]int, v string) {
	if v = validTag(v); v != "" {
		m[v]++
	}
}

// top is the most common value, ties broken by name so the text is stable.
func top(m map[string]int) string {
	best, n := "", 0
	for k, c := range m {
		if c > n || (c == n && k < best) {
			best, n = k, c
		}
	}
	return best
}

func runBucket(days int) string {
	switch {
	case days >= 180:
		return "over six months"
	case days >= 90:
		return "over three months"
	case days >= 30:
		return "over a month"
	case days >= 1:
		return "under a month"
	}
	return ""
}

// NormFact is a fact's text for comparing: lower case, letters and digits only, single spaces.
func NormFact(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
		} else {
			space = true
		}
	}
	return b.String()
}

// newCandidates drops candidates whose normalised text is already among existing or an earlier
// candidate, then asks the model which of the rest are new in meaning (all of them when no model
// answered). It returns the kept indexes into candidates.
func (f *ResearchFeed) newCandidates(ctx context.Context, tenantID uuid.UUID, existing, candidates []string) []int {
	seen := map[string]bool{}
	for _, e := range existing {
		if n := NormFact(e); n != "" {
			seen[n] = true
		}
	}
	var idx []int
	var texts []string
	for i, c := range candidates {
		n := NormFact(c)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		idx = append(idx, i)
		texts = append(texts, c)
	}
	if len(idx) == 0 || f.ai == nil {
		return idx
	}
	keep, ok := f.ai.NewFacts(ctx, tenantID, existing, texts)
	if !ok {
		return idx
	}
	out := make([]int, 0, len(keep))
	for _, k := range keep {
		if k >= 0 && k < len(idx) {
			out = append(out, idx[k])
		}
	}
	sort.Ints(out)
	return out
}

// ---- step 3: the knowledge entry -----------------------------------------------------------

// ResearchEntryID is the derived id of a tenant's "Market research" entry.
func ResearchEntryID(tenantID uuid.UUID) uuid.UUID {
	return knowledge.EntryID(tenantID, ResearchSource, researchSourceID)
}

// upsertKB writes the facts that are new and returns how many. A fact that fills a slot the entry
// already has replaces it; nothing is written when no fact is new.
func (f *ResearchFeed) upsertKB(ctx context.Context, tenantID uuid.UUID, facts []ResearchFact) (int, error) {
	if len(facts) == 0 {
		return 0, nil
	}
	id := ResearchEntryID(tenantID)
	row, err := f.db.KnowledgeBaseEntry.Get(ctx, id)
	if err != nil && !ent.IsNotFound(err) {
		return 0, err
	}
	var kept []ResearchFact
	existing := []string{}
	if row != nil {
		kept = readFacts(row.Metadata)
		existing = contentLines(row.Content)
	}
	bySlot := map[string]int{}
	for i, k := range kept {
		bySlot[k.Key] = i
	}
	texts := make([]string, len(facts))
	for i, fc := range facts {
		texts[i] = fc.Text
	}
	keep := f.newCandidates(ctx, tenantID, existing, texts)
	if len(keep) == 0 {
		return 0, nil
	}
	stamp := f.now().UTC().Format(time.RFC3339)
	content := ""
	if row != nil {
		content = row.Content
	}
	edited := row != nil && row.Metadata["owner_edited"] == true
	for _, i := range keep {
		fc := facts[i]
		fc.At = stamp
		if j, ok := bySlot[fc.Key]; ok {
			old := kept[j].Text
			kept[j] = fc
			if edited {
				content = replaceLine(content, old, fc.Text)
			}
			continue
		}
		bySlot[fc.Key] = len(kept)
		kept = append(kept, fc)
		if edited {
			content = replaceLine(content, "", fc.Text)
		}
	}
	maxFacts := intConfig(ctx, f.db, tenantID, ResearchKBMaxFactsKey, defaultKBMaxFacts, 5, 100)
	if len(kept) > maxFacts {
		sort.SliceStable(kept, func(i, j int) bool { return kept[i].At > kept[j].At })
		kept = kept[:maxFacts]
	}
	if !edited {
		content = renderFacts(kept)
	}
	if row == nil {
		meta := map[string]any{"source": ResearchSource, "source_id": researchSourceID, "synced_at": stamp, "facts": kept}
		err = f.db.KnowledgeBaseEntry.Create().SetID(id).SetTenantID(tenantID).SetCategory("custom").
			SetTitle(ResearchEntryTitle).SetContent(content).SetEmbedded(false).SetTags([]string{"market research"}).
			SetMetadata(meta).OnConflictColumns("id").Ignore().Exec(ctx)
		return len(keep), err
	}
	meta := map[string]any{}
	for k, v := range row.Metadata {
		meta[k] = v
	}
	meta["facts"], meta["synced_at"] = kept, stamp
	// The embedding sweep picks the entry up again (embedded false).
	return len(keep), row.Update().SetContent(content).SetMetadata(meta).SetEmbedded(false).SetChunkCount(0).Exec(ctx)
}

func readFacts(meta map[string]any) []ResearchFact {
	var out []ResearchFact
	if raw, ok := meta["facts"]; ok {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func renderFacts(facts []ResearchFact) string {
	lines := []string{researchEntryIntro}
	for _, f := range facts {
		lines = append(lines, "- "+f.Text)
	}
	return strings.Join(lines, "\n")
}

// contentLines are the entry's lines without list markers, for the comparison.
func contentLines(content string) []string {
	var out []string
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "-*"))
		if l != "" && l != researchEntryIntro {
			out = append(out, l)
		}
	}
	return out
}

// replaceLine swaps the line holding old for next in an entry the owner edited, or appends next
// when old is empty or no longer there. The owner's own lines are never removed.
func replaceLine(content, old, next string) string {
	if old != "" {
		lines := strings.Split(content, "\n")
		for i, l := range lines {
			if NormFact(l) == NormFact(old) {
				lines[i] = "- " + next
				return strings.Join(lines, "\n")
			}
		}
	}
	if strings.TrimSpace(content) == "" {
		return "- " + next
	}
	return strings.TrimRight(content, "\n") + "\n- " + next
}

// ---- step 5: the weekly complaint refresh --------------------------------------------------

// refreshComplaints asks marketflow-ai for the complaint report again when the stored one is
// older than research.complaints_refresh, through the same endpoint and credit rules as the
// owner's search (a cached report is free; a fresh one costs a credit only when it found themes).
// Themes are merged by their fixed key and places by name, so nothing is listed twice. A refusal
// (no credits, quota) or a failure keeps the stored report as it is.
func (f *ResearchFeed) refreshComplaints(ctx context.Context, tenantID uuid.UUID) error {
	if f.complaints == nil {
		return nil
	}
	raw := strings.TrimSpace(svcconfig.Value(ctx, f.db, tenantID, ResearchComplaintsRefreshKey))
	if strings.EqualFold(raw, "off") {
		return nil
	}
	maxAge := defaultComplaintsMaxAge
	if d, ok := svcconfig.ParseDuration(raw, 24*time.Hour, 90*24*time.Hour); ok {
		maxAge = d
	}
	t, err := f.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return err
	}
	prev := readMarketSuggestions(t.Metadata)
	query := ""
	if prev != nil {
		if at, err := time.Parse(time.RFC3339, prev.At); err == nil && f.now().Sub(at) < maxAge {
			return nil
		}
		query = prev.Query
	}
	if strings.TrimSpace(query) == "" {
		if mc, ok := t.Metadata[MetadataKey].(map[string]any); ok {
			query = marketQuery(str(mc["positioning"]))
		}
	}
	if len([]rune(query)) < 8 {
		return nil
	}
	country := ""
	if t.Country != nil && len(strings.TrimSpace(*t.Country)) == 2 {
		country = strings.ToLower(strings.TrimSpace(*t.Country))
	}
	status, body, err := f.complaints(ctx, tenantID, query, country)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return nil // no credits, quota or a failed search: the stored report stays
	}
	var rep struct {
		Themes json.RawMessage `json:"themes"`
		Places json.RawMessage `json:"places"`
	}
	if json.Unmarshal(body, &rep) != nil {
		return fmt.Errorf("complaint report: unreadable reply")
	}
	themes := mergeByKey(prevRaw(prev, true), rep.Themes, "key", 0)
	places := mergeByKey(prevRaw(prev, false), rep.Places, "name", 8)
	if len(themes) == 0 && len(places) == 0 {
		return nil
	}
	out := MarketSuggestions{Query: query, Status: "ready", At: f.now().UTC().Format(time.RFC3339), Themes: themes, Places: places}
	return metastore.SetKeys(ctx, f.db, tenantID, map[string]any{MarketSuggestionsKey: out})
}

func prevRaw(prev *MarketSuggestions, themes bool) json.RawMessage {
	if prev == nil {
		return nil
	}
	if themes {
		return prev.Themes
	}
	return prev.Places
}

// mergeByKey lists the fresh items first, then earlier items whose key the fresh list lacks
// (a theme with no complaints this time drops out, so stale counts do not linger), matching keys
// without case. limit 0 keeps all.
func mergeByKey(earlier, fresh json.RawMessage, key string, limit int) json.RawMessage {
	var a, b []map[string]any
	_ = json.Unmarshal(fresh, &b)
	_ = json.Unmarshal(earlier, &a)
	seen := map[string]bool{}
	out := []map[string]any{}
	add := func(m map[string]any) {
		k := NormFact(str(m[key]))
		if k == "" || seen[k] || (limit > 0 && len(out) >= limit) {
			return
		}
		seen[k] = true
		out = append(out, m)
	}
	for _, m := range b {
		add(m)
	}
	if key != "key" { // themes are a full fresh count; places accumulate
		for _, m := range a {
			add(m)
		}
	}
	if len(out) == 0 {
		return nil
	}
	raw, _ := json.Marshal(out)
	return raw
}

// ---- config and the marketflow-ai client ---------------------------------------------------

// intConfig is the tenant's (else the platform's) whole number for key within [min, max], or fallback.
func intConfig(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string, fallback, min, max int) int {
	n, err := strconv.Atoi(svcconfig.Value(ctx, db, tenantID, key))
	if err != nil || n < min || n > max {
		return fallback
	}
	return n
}

// researchClient calls marketflow-ai's research routes with the internal key.
type researchClient struct {
	base  string
	key   string
	hc    *http.Client
	sleep func(time.Duration)
}

// NewResearchAI returns nil when marketflow-ai is not configured.
func NewResearchAI(aiURL, key string) ResearchAI {
	if aiURL == "" || key == "" {
		return nil
	}
	return &researchClient{base: strings.TrimSuffix(aiURL, "/") + "/api/v1/internal/adintel/", key: key,
		hc: reqid.Client(40 * time.Second), sleep: time.Sleep}
}

// post sends one request, retried once after 2 seconds when marketflow-ai could not be reached or
// answered 5xx. No loop beyond that: the next week tries again.
func (c *researchClient) post(ctx context.Context, path string, in, out any) error {
	body, _ := json.Marshal(in)
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			c.sleep(2 * time.Second)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", c.key)
		resp, err := c.hc.Do(req)
		if err != nil {
			last = err
			if ctx.Err() != nil {
				return err
			}
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode >= 500 {
			last = fmt.Errorf("%s: status %d", path, resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: status %d", path, resp.StatusCode)
		}
		return json.Unmarshal(data, out)
	}
	return last
}

func (c *researchClient) NewFacts(ctx context.Context, tenantID uuid.UUID, existing, candidates []string) ([]int, bool) {
	var out struct {
		New     []int `json:"new"`
		Checked bool  `json:"checked"`
	}
	if err := c.post(ctx, "new-facts", map[string]any{"tenant_id": tenantID.String(), "existing": existing, "candidates": candidates}, &out); err != nil || !out.Checked {
		return nil, false
	}
	return out.New, true
}

func (c *researchClient) SuggestBrand(ctx context.Context, tenantID uuid.UUID, brief map[string]any, facts, earlier []string, max int) ([]BrandSuggestion, bool) {
	var out struct {
		Suggestions []BrandSuggestion `json:"suggestions"`
		Checked     bool              `json:"checked"`
	}
	if err := c.post(ctx, "brand-suggest", map[string]any{"tenant_id": tenantID.String(), "brief": brief, "facts": facts, "earlier": earlier, "max": max}, &out); err != nil || !out.Checked {
		return nil, false
	}
	return out.Suggestions, true
}

// factsHash fingerprints this week's facts, so suggestions are asked for only when they changed.
func factsHash(facts []ResearchFact) string {
	h := sha256.New()
	for _, f := range facts {
		h.Write([]byte(f.Key + "|" + NormFact(f.Text) + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}
