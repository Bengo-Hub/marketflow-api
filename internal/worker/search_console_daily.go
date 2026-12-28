package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/seo"
)

// SearchConsoleDaily is growth plan Phase 6 (owner 2026-12-07): once a day, for every connected
// Search Console property, it submits the platform sitemap (on the property that covers
// MarketFlow's own host) and reads the last 28 days of search terms (data lags about 3 days).
// Results on the platform's property are split by page: /p/{slug} belongs to that tenant and
// /f/{slug} to the funnel's tenant, so every tenant without a website gets its own search terms.
// A tenant's own property gives that tenant all its rows; on the platform's property the pages of
// the domain's own website (the domain itself and www) go to the tenant that connected it. The top terms land in tenant metadata
// "search_console" (one jsonb_set, so a profile save at the same moment keeps its own keys).
// One pod runs it a day (claim); a failing property is logged and the others go on.
type SearchConsoleDaily struct {
	db        *ent.Client
	keys      *encryption.KeyProvider
	claim     func(ctx context.Context, key string, ttl time.Duration) bool
	logger    *zap.Logger
	portalURL string
	base      string // Search Console API host; "" is Google's own
	hc        *http.Client
	nowFn     func() time.Time
	every     time.Duration
}

// SearchConsoleMetaKey is the tenant metadata key the daily read writes.
const SearchConsoleMetaKey = seo.SearchConsoleMetaKey

// scTopTerms bounds the terms kept per tenant; scRowLimit the rows read per property.
const (
	scTopTerms = 50
	scRowLimit = 25000
)

// NewSearchConsoleDaily builds the job; it checks every 6 hours and runs once per UTC day.
func NewSearchConsoleDaily(db *ent.Client, keys *encryption.KeyProvider,
	claim func(ctx context.Context, key string, ttl time.Duration) bool, portalURL string, logger *zap.Logger) *SearchConsoleDaily {
	return &SearchConsoleDaily{db: db, keys: keys, claim: claim, logger: logger.Named("search-console"),
		portalURL: strings.TrimSuffix(portalURL, "/"), hc: &http.Client{Timeout: 60 * time.Second},
		nowFn: time.Now, every: 6 * time.Hour}
}

// Run checks every few hours until ctx ends.
func (j *SearchConsoleDaily) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		j.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (j *SearchConsoleDaily) tick(ctx context.Context) {
	day := j.nowFn().UTC().Format("2006-01-02")
	if j.claim != nil && !j.claim(ctx, "mf:search-console:"+day, 26*time.Hour) {
		return
	}
	accs, err := j.db.ConnectedAccount.Query().Where(
		connectedaccount.AccountTypeEQ("search_console_site"), connectedaccount.StatusNEQ("revoked")).All(ctx)
	if err != nil {
		j.logger.Error("search console properties not read", zap.Error(err))
		return
	}
	tokens := google.NewTokensFor(j.db, j.keys, google.ProviderGoogleAds, google.ProviderGoogleAdsName)
	for _, a := range accs {
		if ctx.Err() != nil {
			return
		}
		if !google.IsWebsite(a.ExternalID) {
			// A creator profile stored before connects left them out: retire the row.
			if err := j.db.ConnectedAccount.UpdateOneID(a.ID).SetStatus("revoked").Exec(ctx); err != nil {
				j.logger.Warn("creator profile row not retired", zap.String("site", a.ExternalID), zap.Error(err))
			}
			continue
		}
		if err := j.property(ctx, tokens, a); err != nil {
			j.logger.Warn("search console property skipped", zap.String("tenant", a.TenantID.String()),
				zap.String("site", a.ExternalID), zap.Error(err))
		}
	}
}

func (j *SearchConsoleDaily) property(ctx context.Context, tokens *google.Tokens, a *ent.ConnectedAccount) error {
	access, err := tokens.AccessToken(ctx, a)
	if err != nil {
		return err
	}
	sc := google.SearchConsole{Base: j.base, HTTP: j.hc, AccessToken: access}
	platform := coversHost(a.ExternalID, hostOf(j.portalURL))
	if platform {
		if err := sc.SubmitSitemap(ctx, a.ExternalID, sitemapFor(a.ExternalID, j.portalURL)); err != nil {
			j.logger.Warn("platform sitemap not submitted", zap.String("site", a.ExternalID), zap.Error(err))
		}
	}
	end := j.nowFn().UTC().AddDate(0, 0, -3)
	start := end.AddDate(0, 0, -27)
	rows, err := sc.SearchAnalytics(ctx, a.ExternalID, google.SCQuery{Start: start, End: end,
		Dimensions: []string{"query", "page"}, RowLimit: scRowLimit})
	if err != nil {
		return err
	}
	byTenant := map[uuid.UUID][]google.SCRow{}
	if platform {
		byTenant, err = j.splitPlatformRows(ctx, rows)
		if err != nil {
			return err
		}
		if own := ownSiteRows(a.ExternalID, hostOf(j.portalURL), rows); len(own) > 0 {
			byTenant[a.TenantID] = append(byTenant[a.TenantID], own...)
		}
	} else {
		byTenant[a.TenantID] = rows
	}
	for tid, rs := range byTenant {
		summary := SearchTermsSummary{UpdatedAt: j.nowFn().UTC(), Start: start.Format("2006-01-02"),
			End: end.Format("2006-01-02"), Property: a.ExternalID, Terms: TopSearchTerms(rs, scTopTerms)}
		if err := j.save(ctx, tid, summary); err != nil {
			j.logger.Warn("search terms not saved", zap.String("tenant", tid.String()), zap.Error(err))
		}
	}
	return nil
}

// ownSiteRows keeps the rows of the property's own website: the domain itself and its www host,
// never the portal. Other subdomains are apps that serve many tenants, so they are nobody's.
func ownSiteRows(property, portalHost string, rows []google.SCRow) []google.SCRow {
	domain, ok := strings.CutPrefix(property, "sc-domain:")
	if !ok {
		return nil // a URL prefix property that covers the portal is the portal
	}
	var out []google.SCRow
	for _, r := range rows {
		if len(r.Keys) < 2 {
			continue
		}
		if h := hostOf(r.Keys[1]); h != portalHost && (h == domain || h == "www."+domain) {
			out = append(out, r)
		}
	}
	return out
}

// splitPlatformRows gives each /p/{slug} row to that tenant and each /f/{slug} row to the funnel's.
func (j *SearchConsoleDaily) splitPlatformRows(ctx context.Context, rows []google.SCRow) (map[uuid.UUID][]google.SCRow, error) {
	profiles, funnels := map[string][]google.SCRow{}, map[string][]google.SCRow{}
	for _, r := range rows {
		if len(r.Keys) < 2 {
			continue
		}
		if hostOf(r.Keys[1]) != hostOf(j.portalURL) {
			continue
		}
		kind, slug := PublicPageOf(r.Keys[1])
		switch kind {
		case "p":
			profiles[slug] = append(profiles[slug], r)
		case "f":
			funnels[slug] = append(funnels[slug], r)
		}
	}
	out := map[uuid.UUID][]google.SCRow{}
	if len(profiles) > 0 {
		ts, err := j.db.Tenant.Query().Where(enttenant.SlugIn(keysOf(profiles)...)).Select(enttenant.FieldID, enttenant.FieldSlug).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			out[t.ID] = append(out[t.ID], profiles[t.Slug]...)
		}
	}
	if len(funnels) > 0 {
		fs, err := j.db.Funnel.Query().Where(funnel.SlugIn(keysOf(funnels)...)).Select(funnel.FieldTenantID, funnel.FieldSlug).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, f := range fs {
			out[f.TenantID] = append(out[f.TenantID], funnels[f.Slug]...)
		}
	}
	return out, nil
}

func (j *SearchConsoleDaily) save(ctx context.Context, tid uuid.UUID, s SearchTermsSummary) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// The search terms are not a change to the business's page: keep updated_at, which the sitemap's
	// lastmod and the IndexNow job read.
	prev, err := j.db.Tenant.Query().Where(enttenant.ID(tid)).Select(enttenant.FieldUpdatedAt).Only(ctx)
	if err != nil {
		return err
	}
	col := enttenant.FieldMetadata
	return j.db.Tenant.Update().Where(enttenant.ID(tid)).SetUpdatedAt(prev.UpdatedAt).
		Modify(func(u *sql.UpdateBuilder) {
			u.Set(col, sql.ExprFunc(func(b *sql.Builder) {
				b.WriteString("jsonb_set(COALESCE(" + col + ", '{}'::jsonb), '{" + SearchConsoleMetaKey + "}', ")
				b.Arg(string(raw))
				b.WriteString("::jsonb)")
			}))
		}).Exec(ctx)
}

// SearchTermsSummary and SearchTerm are the seo module's: the insights route reads what this job
// writes.
type (
	SearchTermsSummary = seo.SearchTermsSummary
	SearchTerm         = seo.SearchTerm
)

// TopSearchTerms sums rows per query (a query can reach several pages), keeps the page with the
// most impressions, and returns the n terms with the most impressions.
func TopSearchTerms(rows []google.SCRow, n int) []SearchTerm {
	type acc struct {
		t       SearchTerm
		posW    float64
		topImpr float64
	}
	by := map[string]*acc{}
	for _, r := range rows {
		if len(r.Keys) == 0 || strings.TrimSpace(r.Keys[0]) == "" {
			continue
		}
		q := r.Keys[0]
		a := by[q]
		if a == nil {
			a = &acc{t: SearchTerm{Query: q}}
			by[q] = a
		}
		a.t.Clicks += r.Clicks
		a.t.Impressions += r.Impressions
		a.posW += r.Position * r.Impressions
		if len(r.Keys) > 1 && r.Impressions > a.topImpr {
			a.topImpr, a.t.Page = r.Impressions, r.Keys[1]
		}
	}
	out := make([]SearchTerm, 0, len(by))
	for _, a := range by {
		if a.t.Impressions > 0 {
			a.t.CTR = a.t.Clicks / a.t.Impressions
			a.t.Position = a.posW / a.t.Impressions
		}
		out = append(out, a.t)
	}
	sort.Slice(out, func(i, k int) bool {
		if out[i].Impressions != out[k].Impressions {
			return out[i].Impressions > out[k].Impressions
		}
		return out[i].Query < out[k].Query
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// PublicPageOf reads a MarketFlow public page address: ("p", slug) for a profile, ("f", slug) for a
// funnel, ("", "") for anything else.
func PublicPageOf(page string) (kind, slug string) {
	u, err := url.Parse(page)
	if err != nil {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || (parts[0] != "p" && parts[0] != "f") || parts[1] == "" {
		return "", ""
	}
	s, err := url.PathUnescape(parts[1])
	if err != nil {
		return "", ""
	}
	return parts[0], s
}

// coversHost says a Search Console property covers host: a domain property covers the domain and
// its subdomains, a URL prefix property only its own host.
func coversHost(property, host string) bool {
	if host == "" {
		return false
	}
	if d, ok := strings.CutPrefix(property, "sc-domain:"); ok {
		return host == d || strings.HasSuffix(host, "."+d)
	}
	return hostOf(property) == host
}

// sitemapFor is the sitemap a property on the portal's host may submit. Google refuses one outside the
// property's own folder, so a business that verified only its public page (/p/{slug}/) submits that
// page's sitemap.
func sitemapFor(property, portalURL string) string {
	if folder := strings.TrimRight(property, "/"); strings.HasPrefix(folder, portalURL+"/p/") {
		return folder + "/sitemap.xml"
	}
	return portalURL + "/sitemap.xml"
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func keysOf(m map[string][]google.SCRow) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
