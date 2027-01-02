package adcampaigns

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Errors for the handler.
var (
	ErrNoAccount   = errors.New("ad account not found")
	ErrNotToggable = errors.New("this campaign cannot be paused or resumed from MarketFlow")
)

// UnreadableError means the campaign's ad account could not be read, so nobody knows whether the
// campaign is still there. Its page used to say "campaign not found" (2026-12-28, Google's 401).
type UnreadableError struct{ Reason string }

func (e *UnreadableError) Error() string { return e.Reason }

// maxParallelReads bounds the platform reads one list makes at once (one small node).
const maxParallelReads = 4

// Service builds the unified list.
type Service struct {
	db      *ent.Client
	sources map[string]Source
	cache   *sharedcache.Aside
	logger  *zap.Logger
	now     func() time.Time
	// website reads the business's website from its account profile (auth-api), for the Google
	// public page when tenant metadata has none (owner 2026-11-30: no public link showed).
	website func(ctx context.Context, slug string) string
	// budget is what budget changes need (budget.go).
	budget BudgetDeps
}

// WithWebsite sets the account profile website lookup.
func (s *Service) WithWebsite(fn func(ctx context.Context, slug string) string) *Service {
	s.website = fn
	return s
}

// New wires the three platform sources.
func New(db *ent.Client, keys *encryption.KeyProvider, metaClient *meta.Client, tiktokClient *tiktok.Client, cache *sharedcache.Aside, logger *zap.Logger) *Service {
	hc := &http.Client{Timeout: 30 * time.Second}
	return NewWithSources(db, cache, logger,
		googleSource{db: db, keys: keys, tokens: google.NewTokensFor(db, keys, google.ProviderGoogleAds, google.ProviderGoogleAdsName), hc: hc},
		metaSource{db: db, keys: keys, client: metaClient},
		tiktokSource{db: db, keys: keys, client: tiktokClient})
}

// NewWithSources is New with explicit sources (tests).
func NewWithSources(db *ent.Client, cache *sharedcache.Aside, logger *zap.Logger, sources ...Source) *Service {
	m := map[string]Source{}
	for _, s := range sources {
		m[s.Platform()] = s
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{db: db, sources: m, cache: cache, logger: logger.Named("adcampaigns"), now: time.Now}
}

// CacheTTL is how long a platform read is reused (service config ads.campaigns_cache, default 30
// minutes, owner 2026-11-29); Refresh reads again.
func (s *Service) CacheTTL(ctx context.Context) time.Duration {
	return svcconfig.Duration(ctx, s.db, uuid.Nil, "ads.campaigns_cache", 30*time.Minute, time.Minute, 24*time.Hour)
}

// Result is the list answer.
type Result struct {
	Data         []Row         `json:"data"`
	Sources      []SourceState `json:"sources"`
	Platforms    []string      `json:"platforms"` // platforms with a connected ad account
	CacheMinutes int           `json:"cache_minutes"`
	Days         int           `json:"days"`
}

type cachedRead struct {
	Rows   []Row     `json:"rows"`
	ReadAt time.Time `json:"read_at"`
}

func (s *Service) accounts(ctx context.Context, tid uuid.UUID) ([]*ent.ConnectedAccount, error) {
	types := make([]string, 0, len(s.sources))
	for _, src := range s.sources {
		types = append(types, src.AccountType())
	}
	return s.db.ConnectedAccount.Query().
		Where(connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeIn(types...), connectedaccount.StatusNEQ("revoked")).
		Order(ent.Asc(connectedaccount.FieldDisplayName)).Limit(50).All(ctx)
}

func (s *Service) sourceFor(acc *ent.ConnectedAccount) Source {
	for _, src := range s.sources {
		if src.AccountType() == acc.AccountType {
			return src
		}
	}
	return nil
}

func cacheKey(accID uuid.UUID, days int) string { return fmt.Sprintf("mf:adcamp:%s:%d", accID, days) }

// readAccount is one account's campaigns for the period, from the cache when fresh.
func (s *Service) readAccount(ctx context.Context, acc *ent.ConnectedAccount, days int, refresh bool) (cachedRead, error) {
	src := s.sourceFor(acc)
	if src == nil {
		return cachedRead{}, fmt.Errorf("no reader for %s", acc.AccountType)
	}
	to := s.now().UTC()
	from := to.AddDate(0, 0, -(days - 1))
	fetch := func(ctx context.Context) (cachedRead, error) {
		rows, err := src.List(ctx, acc, from, to)
		if err != nil {
			return cachedRead{}, err
		}
		return cachedRead{Rows: rows, ReadAt: s.now().UTC()}, nil
	}
	if s.cache == nil {
		return fetch(ctx)
	}
	key := cacheKey(acc.ID, days)
	if refresh {
		s.cache.Invalidate(ctx, key)
	}
	return sharedcache.GetOrSet(ctx, s.cache, key, s.CacheTTL(ctx), fetch)
}

// List is every campaign of the tenant's connected ad accounts over the last days (7, 14, 30 or
// 90), merged with MarketFlow's own records. One account failing never empties the list: its
// error is reported in Sources.
func (s *Service) List(ctx context.Context, tid uuid.UUID, days int, refresh bool) (*Result, error) {
	days = clampDays(days)
	accs, err := s.accounts(ctx, tid)
	if err != nil {
		return nil, err
	}
	locals, err := s.db.Campaign.Query().Where(campaign.TenantID(tid), campaign.ScopeEQ("tenant")).
		Order(ent.Desc(campaign.FieldCreatedAt)).Limit(500).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("read campaigns: %w", err)
	}
	live := lastLive(locals)
	res := &Result{Days: days, CacheMinutes: int(s.CacheTTL(ctx) / time.Minute), Data: []Row{}, Sources: []SourceState{}}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, maxParallelReads)
	)
	seen := map[string]bool{}
	for _, acc := range accs {
		src := s.sourceFor(acc)
		if src == nil {
			continue
		}
		if !seen[src.Platform()] {
			seen[src.Platform()] = true
			res.Platforms = append(res.Platforms, src.Platform())
		}
		wg.Add(1)
		go func(acc *ent.ConnectedAccount, platform string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			defer cancel()
			read, err := s.readAccount(rctx, acc, days, refresh)
			if err == nil && !refresh && platform == Meta && (outrun(read.ReadAt, live, s.now()) || read.limitStale(s.now())) {
				read, err = s.readAccount(rctx, acc, days, true)
			}
			st := SourceState{Platform: platform, AccountID: acc.ID.String(), AccountName: acc.DisplayName, ReadAt: read.ReadAt}
			if err != nil {
				st.Error = readError(err)
				s.logger.Warn("campaign read", zap.String("account", acc.ID.String()), zap.Error(err))
			}
			cur, _ := acc.Metadata["currency"].(string)
			asks := asksOf(acc)
			mu.Lock()
			defer mu.Unlock()
			res.Sources = append(res.Sources, st)
			for _, r := range read.Rows {
				r.Key = platform + ":" + acc.ID.String() + ":" + r.ExternalID
				r.AccountID, r.AccountName = acc.ID.String(), acc.DisplayName
				if r.Currency == "" {
					r.Currency = cur
				}
				markAsked(&r, asks)
				res.Data = append(res.Data, r)
			}
		}(acc, src.Platform())
	}
	wg.Wait()
	sort.Strings(res.Platforms)
	s.merge(ctx, tid, res, locals)
	s.viewLinks(ctx, tid, res.Data)
	sort.SliceStable(res.Data, func(i, j int) bool {
		a, b := statusRank(res.Data[i].Status), statusRank(res.Data[j].Status)
		if a != b {
			return a < b
		}
		return res.Data[i].Spend > res.Data[j].Spend
	})
	sort.Slice(res.Sources, func(i, j int) bool { return res.Sources[i].AccountName < res.Sources[j].AccountName })
	return res, nil
}

// merge links platform rows to the MarketFlow records that launched them (one row each, with the
// record's leads) and adds the records that run on no platform yet (drafts, organic, manual).
func (s *Service) merge(ctx context.Context, tid uuid.UUID, res *Result, locals []*ent.Campaign) {
	ids := make([]uuid.UUID, 0, len(locals))
	byExt := map[string]*ent.Campaign{}
	for _, c := range locals {
		ids = append(ids, c.ID)
		if ext := externalIDOf(c); ext != "" {
			byExt[c.Platform+":"+ext] = c
		}
	}
	leads := s.leadCounts(ctx, tid, ids)
	// Leads whose ad click was resolved to a platform campaign with no record (click.go).
	clicks := s.clickLeadCounts(ctx, tid)
	used := map[uuid.UUID]bool{}
	for i := range res.Data {
		r := &res.Data[i]
		r.Leads = clicks[r.Platform+":"+r.ExternalID]
		if c, ok := byExt[r.Platform+":"+r.ExternalID]; ok {
			id := c.ID
			r.CampaignID, r.MadeInMF, r.Leads = &id, true, leads[c.ID]+r.Leads
			// The goal as the owner chose it: Meta calls "WhatsApp chats" Engagement (owner, 2027-01-01:
			// "why did the add change to engagement").
			r.Objective, r.ResultsAre = cmp.Or(adsmanager.GoalName(c), r.Objective), adsmanager.ResultName(c)
			markLaunch(r, c, s.now())
			used[c.ID] = true
		}
	}
	for _, c := range locals {
		if used[c.ID] {
			continue
		}
		id := c.ID
		p := c.Platform
		if p != Google && p != Meta && p != TikTok {
			p = MarketFlow
		}
		r := Row{Key: MarketFlow + ":" + c.ID.String(), Platform: p, CampaignID: &id, MadeInMF: true, Name: c.Name,
			Status: localStatus(c.Status), PlatformStatus: c.Status, Objective: cmp.Or(adsmanager.GoalName(c), humanWord(c.CampaignType)), Leads: leads[c.ID],
			ResultsAre: adsmanager.ResultName(c), ExternalID: externalIDOf(c)}
		r.Currency = c.Currency
		linkLaunchAccount(&r, c)
		markLaunch(&r, c, s.now())
		if c.BudgetDaily != nil {
			r.DailyBudget = *c.BudgetDaily
		}
		if c.StartDate != nil {
			r.StartDate = c.StartDate.Format(time.DateOnly)
		}
		if c.EndDate != nil {
			r.EndDate = c.EndDate.Format(time.DateOnly)
		}
		res.Data = append(res.Data, r)
	}
}

// externalIDOf is the platform's campaign id of a MarketFlow record that launched one.
func externalIDOf(c *ent.Campaign) string {
	switch c.Platform {
	case Meta:
		if c.MetaCampaignID != nil {
			return *c.MetaCampaignID
		}
	case Google:
		if g, ok := c.Metadata["google"].(map[string]any); ok {
			res, _ := g["campaign_resource"].(string)
			if i := strings.LastIndex(res, "/"); i >= 0 {
				return res[i+1:]
			}
		}
	case TikTok:
		if t, ok := c.Metadata["tiktok"].(map[string]any); ok {
			id, _ := t["campaign_id"].(string)
			return id
		}
	}
	return ""
}

func (s *Service) leadCounts(ctx context.Context, tid uuid.UUID, ids []uuid.UUID) map[uuid.UUID]int {
	out := map[uuid.UUID]int{}
	if len(ids) == 0 {
		return out
	}
	var rows []struct {
		CampaignID uuid.UUID `json:"campaign_id"`
		Count      int       `json:"count"`
	}
	if err := s.db.Lead.Query().Where(lead.TenantID(tid), lead.CampaignIDIn(ids...)).
		GroupBy(lead.FieldCampaignID).Aggregate(ent.Count()).Scan(ctx, &rows); err != nil {
		s.logger.Warn("lead counts", zap.Error(err))
		return out
	}
	for _, r := range rows {
		out[r.CampaignID] = r.Count
	}
	return out
}

// viewLinks sets the public page for each platform's rows: Google's Ads Transparency Center for
// the business's website, Meta's Ad Library for its Page, TikTok's Ad Library for the advertiser.
func (s *Service) viewLinks(ctx context.Context, tid uuid.UUID, rows []Row) {
	domain := ""
	hostOf := func(v string) string {
		v = strings.TrimSpace(v)
		if v != "" && !strings.Contains(v, "://") {
			v = "https://" + v
		}
		if u, err := url.Parse(v); err == nil && u.Host != "" {
			return strings.TrimPrefix(strings.ToLower(u.Host), "www.")
		}
		return ""
	}
	if t, err := s.db.Tenant.Get(ctx, tid); err == nil {
		for _, k := range []string{"website", "website_url"} {
			if v, _ := t.Metadata[k].(string); v != "" {
				if d := hostOf(v); d != "" {
					domain = d
					break
				}
			}
		}
		if domain == "" && s.website != nil {
			domain = hostOf(s.website(ctx, t.Slug))
		}
	}
	page := ""
	if p, err := s.db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ("facebook_page"),
		connectedaccount.StatusEQ("active")).First(ctx); err == nil {
		page = p.ExternalID
	}
	for i := range rows {
		r := &rows[i]
		switch r.Platform {
		case Google:
			if domain != "" {
				r.ViewURL = "https://adstransparency.google.com/?region=KE&domain=" + url.QueryEscape(domain)
			}
		case Meta:
			if page != "" {
				r.ViewURL = "https://www.facebook.com/ads/library/?active_status=all&ad_type=all&country=KE&view_all_page_id=" + url.QueryEscape(page)
			}
		case TikTok:
			if r.AccountName != "" {
				r.ViewURL = "https://library.tiktok.com/ads?region=all&adv_name=" + url.QueryEscape(r.AccountName)
			}
		}
	}
}

// Detail is one platform campaign's row and its results per day.
type Detail struct {
	Row    Row         `json:"row"`
	Days   []Day       `json:"days"`
	Source SourceState `json:"source"`
}

// Get reads one campaign with its daily results over the last days.
func (s *Service) Get(ctx context.Context, tid uuid.UUID, platform, accountID, externalID string, days int) (*Detail, error) {
	days = clampDays(days)
	acc, src, err := s.account(ctx, tid, platform, accountID)
	if err != nil {
		return nil, err
	}
	list, err := s.List(ctx, tid, days, false)
	if err != nil {
		return nil, err
	}
	d := &Detail{Days: []Day{}}
	key := platform + ":" + acc.ID.String() + ":" + externalID
	for _, r := range list.Data {
		if r.Key == key {
			d.Row = r
		}
	}
	for _, st := range list.Sources {
		if st.AccountID == acc.ID.String() {
			d.Source = st
		}
	}
	if d.Row.Key == "" && d.Source.Error != "" {
		return nil, &UnreadableError{Reason: d.Source.Error}
	}
	if d.Row.Key == "" {
		return nil, ErrNoAccount
	}
	// What the campaign's settings say on top of its status reasons (read only, best effort).
	if dg, ok := src.(Diagnoser); ok {
		addFixes(&d.Row, dg.Diagnose(ctx, acc, externalID, d.Row))
	}
	to := s.now().UTC()
	from := to.AddDate(0, 0, -(days - 1))
	dayRows, err := src.Days(ctx, acc, externalID, from, to)
	if err != nil {
		d.Source.Error = readError(err)
		return d, nil
	}
	d.Days = dayRows
	if d.Row.addUp(dayRows) {
		d.Source.ReadAt = s.now().UTC()
	}
	// What the daily results show that no status names (adhealth, every platform).
	addFixes(&d.Row, s.resultFixes(ctx, tid, d.Row, dayRows, from, s.readLive(ctx, src, acc, d.Row)))
	return d, nil
}

// readError is why an account could not be read, as people see it. A login Meta ended says what to
// do instead of Meta's own code (owner, 2026-12-28: "400 (code 190)" explained nothing).
func readError(err error) string {
	if meta.LoginEnded(err) {
		return meta.LoginEndedText
	}
	var ae *google.AdsError
	if errors.Is(err, google.ErrSignInEnded) || (errors.As(err, &ae) && ae.Status == http.StatusUnauthorized) {
		return google.ErrSignInEnded.Error()
	}
	return err.Error()
}

// addFixes adds the fixes the row does not have yet (by code) and keeps blocking ones first.
func addFixes(r *Row, fs []Fix) {
	seen := map[string]bool{}
	for _, f := range r.Fixes {
		seen[f.Code] = true
	}
	for _, f := range fs {
		if !seen[f.Code] {
			seen[f.Code] = true
			r.Fixes = append(r.Fixes, f)
		}
	}
	sortFixes(r.Fixes)
}

// SetActive pauses or resumes a campaign on its platform (admins only, routed by the rbac gate),
// keeps a MarketFlow record that launched it in step, and drops the cached reads of the account.
func (s *Service) SetActive(ctx context.Context, tid uuid.UUID, platform, accountID, externalID string, active bool) error {
	acc, src, err := s.account(ctx, tid, platform, accountID)
	if err != nil {
		return err
	}
	records := s.recordsOf(ctx, tid, platform, externalID)
	if active {
		if handled, err := s.resumeLaunch(ctx, records); handled {
			return err
		}
	}
	err = src.SetActive(ctx, acc, externalID, active)
	s.noteLock(ctx, acc, err)
	if err != nil {
		return err
	}
	status := "paused"
	if active {
		status = "active"
		s.dropAsk(ctx, acc, externalID) // running again, so an open delete no longer holds
	}
	for _, c := range records {
		if left := adsmanager.Unfinished(c); left != nil && left.Failed {
			continue // it stays failed, so Try again stays possible
		}
		_ = s.db.Campaign.UpdateOneID(c.ID).SetStatus(status).Exec(ctx)
	}
	if s.cache != nil {
		keys := []string{}
		for _, d := range []int{7, 14, 30, 90} {
			keys = append(keys, cacheKey(acc.ID, d))
		}
		s.cache.Invalidate(ctx, keys...)
	}
	return nil
}

func (s *Service) account(ctx context.Context, tid uuid.UUID, platform, accountID string) (*ent.ConnectedAccount, Source, error) {
	src, ok := s.sources[platform]
	if !ok {
		return nil, nil, ErrNoAccount
	}
	id, err := uuid.Parse(accountID)
	if err != nil {
		return nil, nil, ErrNoAccount
	}
	acc, err := s.db.ConnectedAccount.Query().Where(connectedaccount.IDEQ(id), connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(src.AccountType()), connectedaccount.StatusNEQ("revoked")).Only(ctx)
	if err != nil {
		return nil, nil, ErrNoAccount
	}
	return acc, src, nil
}

func clampDays(d int) int {
	switch d {
	case 7, 14, 30, 90:
		return d
	}
	return 30
}

func localStatus(s string) string {
	switch s {
	case "draft", "pending":
		return StatusDraft
	case "launching":
		return StatusInReview
	case "active", "paused", "completed", "failed":
		return s
	}
	return s
}

func statusRank(s string) int {
	switch s {
	case StatusActive:
		return 0
	case StatusInReview, StatusNotDelivering:
		return 1
	case StatusPaused:
		return 2
	case StatusDraft:
		return 3
	case StatusCompleted:
		return 4
	case StatusFailed:
		return 5
	}
	return 6
}
