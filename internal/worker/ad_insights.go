package worker

import (
	"context"
	"database/sql"
	"fmt"
	sharedcache "github.com/Bengo-Hub/cache"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"go.uber.org/zap"
)

// AdInsights is a recurring cron that pulls per-campaign metrics from every
// supported ad platform and upserts one AdMetrics row per (campaign, date).
// Runs every 15 minutes; each execution is idempotent thanks to the unique
// (campaign_id, date) index. Only Meta is wired today — Google Ads /
// TikTok / LinkedIn / X polls can be added as platforms gain tenant adoption.
type AdInsights struct {
	db       *ent.Client
	interval time.Duration
	logger   *zap.Logger
	meta     *meta.Client
	resolver func(ctx context.Context, tenantID string) (accessToken string, ok bool)
	// adToken returns a boost's own ad-account token (ads_read); nil uses the Page resolver.
	adToken func(ctx context.Context, c *ent.Campaign) (string, bool)
	// pause pauses a boost on Meta and tells the owner (auto-pause); nil turns auto-pause off.
	pause func(ctx context.Context, c *ent.Campaign, reason string) error
	// optimiserOn turns on the budget optimiser; optimiserNotice tells the owner of each pause.
	optimiserOn     bool
	optimiserNotice OptimiserNotice
}

// WithBoosts reads boosts with their ad-account token and turns on auto-pause.
func (a *AdInsights) WithBoosts(adToken func(ctx context.Context, c *ent.Campaign) (string, bool),
	pause func(ctx context.Context, c *ent.Campaign, reason string) error) *AdInsights {
	a.adToken, a.pause = adToken, pause
	return a
}

// NewAdInsights constructs the insights cron.
// `resolver` returns the tenant's Meta page access token (already decrypted)
// so we don't couple the worker to ProviderSetting decoding logic.
func NewAdInsights(db *ent.Client, interval time.Duration, resolver func(ctx context.Context, tenantID string) (string, bool), logger *zap.Logger) *AdInsights {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	return &AdInsights{
		db:       db,
		interval: interval,
		meta:     meta.NewClient(""),
		resolver: resolver,
		logger:   logger.Named("ad-insights"),
	}
}

// WithMetaSecret makes the insights calls carry appsecret_proof (the Meta app
// requires it when "Require app secret" is on).
func (a *AdInsights) WithMetaSecret(secret meta.SecretSource) *AdInsights {
	a.meta.WithSecret(secret)
	return a
}

// Run blocks until ctx is cancelled, firing tick() every `interval`.
func (a *AdInsights) Run(ctx context.Context) {
	if a.db == nil || a.resolver == nil {
		a.logger.Warn("ad-insights cron disabled — DB or resolver missing")
		return
	}
	tk := time.NewTicker(a.interval)
	defer tk.Stop()
	a.logger.Info("ad-insights cron started", zap.Duration("interval", a.interval))
	// Run once immediately so K8s observers see activity quickly.
	a.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			a.tick(ctx)
		}
	}
}

func (a *AdInsights) tick(ctx context.Context) {
	// Runs on every replica's ticker; only the first replica in each period does the work.
	if !sharedcache.ClaimPeriod(ctx, "marketflow:ad-insights", a.interval) {
		return
	}
	// Only look at campaigns the tenant has actually wired up to Meta —
	// identified by a non-empty meta_campaign_id.
	rows, err := a.db.Campaign.Query().
		Where(
			campaign.PlatformEQ("meta"),
			campaign.StatusEQ("active"),
			campaign.MetaCampaignIDNEQ(""),
		).
		All(ctx)
	if err != nil {
		a.logger.Warn("query campaigns failed", zap.Error(err))
		return
	}
	for _, c := range rows {
		a.syncCampaign(ctx, c)
	}
}

func (a *AdInsights) syncCampaign(ctx context.Context, c *ent.Campaign) {
	token, ok := "", false
	if c.ConnectedAccountID != nil && a.adToken != nil {
		token, ok = a.adToken(ctx, c)
	}
	if !ok {
		token, ok = a.resolver(ctx, c.TenantID.String())
	}
	if !ok || token == "" {
		return
	}
	if c.MetaCampaignID == nil || *c.MetaCampaignID == "" {
		return
	}
	metaCampaignID := *c.MetaCampaignID
	ins, err := a.meta.GetCampaignInsights(ctx, token, metaCampaignID)
	if err != nil {
		a.logger.Debug("insights fetch skipped",
			zap.String("campaign", c.ID.String()), zap.Error(err))
		return
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	impressions := parseInt64(ins.Impressions)
	clicks := parseInt64(ins.Clicks)
	spend := parseFloat(ins.Spend)
	leads, conversations := ins.Results()
	ctr := parseFloat(ins.CTR)
	var cpl float64
	if results := leads + conversations; results > 0 {
		cpl = spend / float64(results)
	}
	currency := ins.Currency
	if currency == "" && c.Currency != "" {
		currency = c.Currency
	}

	// Upsert one row per (campaign, day). Ent's sql/upsert feature makes this
	// a single round-trip; we rely on the unique index on (campaign_id, date).
	err = a.db.AdMetrics.Create().
		SetTenantID(c.TenantID).
		SetCampaignID(c.ID).
		SetPlatform("meta").
		SetExternalCampaignID(metaCampaignID).
		SetDate(today).
		SetImpressions(impressions).
		SetClicks(clicks).
		SetSpend(spend).
		SetLeads(leads).
		SetConversions(conversations).
		SetCtr(ctr).
		SetCpl(cpl).
		SetCurrency(currency).
		OnConflictColumns(admetrics.FieldCampaignID, admetrics.FieldDate).
		UpdateNewValues().
		Exec(ctx)
	if err != nil {
		a.logger.Warn("ad_metrics upsert failed",
			zap.String("campaign", c.ID.String()), zap.Error(err))
		return
	}
	if a.pause != nil && c.ConnectedAccountID != nil {
		a.autoPause(ctx, c)
	}
	if c.ConnectedAccountID != nil {
		// A live boost's ads are read once: their results reach each creative (the learning loop)
		// and the optimiser pauses clear losers among them.
		if st, ok := boostLaunchState(c); ok && st.Stage == adsmanager.StageLive && st.AdSetID != "" {
			rows, err := a.meta.GetAdLifetimeInsights(ctx, token, st.AdSetID)
			if err != nil {
				a.logger.Debug("ad insights skipped", zap.String("campaign", c.ID.String()), zap.Error(err))
			} else {
				a.creativeInsights(ctx, c, rows)
				a.dynamicAssets(ctx, c, token, st, time.Now())
				if a.optimiserOn {
					a.optimise(ctx, c, token, st, rows, a.minSpendFor(ctx, c))
				}
			}
		}
	}
	if c.ConnectedAccountID != nil {
		a.recordFinalSpend(ctx, c)
	}
	a.logger.Debug("ad_metrics upserted",
		zap.String("campaign", c.ID.String()),
		zap.Int64("impressions", impressions),
		zap.Int64("clicks", clicks),
		zap.Float64("spend", spend),
	)
}

func parseInt64(s string) int64 {
	if s == "" {
		return 0
	}
	var n int64
	for _, r := range s {
		if r < '0' || r > '9' {
			return n
		}
		n = n*10 + int64(r-'0')
	}
	return n
}

func parseFloat(s string) float64 {
	if s == "" {
		return 0
	}
	var whole, frac int64
	var scale float64 = 1
	inFrac := false
	for _, r := range s {
		if r == '.' {
			inFrac = true
			continue
		}
		if r < '0' || r > '9' {
			break
		}
		if inFrac {
			frac = frac*10 + int64(r-'0')
			scale *= 10
		} else {
			whole = whole*10 + int64(r-'0')
		}
	}
	return float64(whole) + float64(frac)/scale
}

// Ensure sql import is referenced so we keep the dependency consistent with
// other workers that use *sql.DB for low-level queries.
var _ = (*sql.DB)(nil)

// Auto-pause (Sprint 18): a boost whose cost per result runs above the tenant's ceiling, once it
// has spent enough to judge, is paused on Meta and the owner is told once. The budget and the end
// date need no rule here: a lifetime budget with an end time stops on Meta by itself.
const (
	tenantMaxCPLKey   = "ads_max_cpl"
	tenantMinSpendKey = "ads_min_spend_to_judge"
	defaultMinSpend   = 500.0
)

func (a *AdInsights) autoPause(ctx context.Context, c *ent.Campaign) {
	if _, done := c.Metadata["auto_paused_at"]; done {
		return
	}
	t, err := a.db.Tenant.Get(ctx, c.TenantID)
	if err != nil {
		return
	}
	minSpend, _ := t.Metadata[tenantMinSpendKey].(float64)
	if minSpend <= 0 {
		minSpend = defaultMinSpend
	}
	reason := a.tenantCPLReason(ctx, c, t, minSpend)
	if reason == "" {
		// The agent's own stop rule, when the boost runs an autopilot's video (Sprint 20).
		reason = a.autopilotCPLReason(ctx, c, minSpend, time.Now())
	}
	if reason == "" {
		return
	}
	if err := a.pause(ctx, c, reason); err != nil {
		a.logger.Warn("auto-pause failed", zap.String("campaign", c.ID.String()), zap.Error(err))
	}
}

// tenantCPLReason is the tenant-wide ceiling (ads_max_cpl) on the boost's lifetime totals; ""
// when it holds or the tenant set no ceiling.
func (a *AdInsights) tenantCPLReason(ctx context.Context, c *ent.Campaign, t *ent.Tenant, minSpend float64) string {
	maxCPL, _ := t.Metadata[tenantMaxCPLKey].(float64)
	if maxCPL <= 0 {
		return "" // the tenant set no ceiling
	}
	// Lifetime totals from the daily rows (the unique (campaign_id, date) index keeps it small).
	var totals []struct {
		Spend   float64 `json:"sum_spend"`
		Leads   int64   `json:"sum_leads"`
		Convers int64   `json:"sum_conversions"`
	}
	if err := a.db.AdMetrics.Query().Where(admetrics.CampaignID(c.ID)).
		Aggregate(ent.As(ent.Sum(admetrics.FieldSpend), "sum_spend"), ent.As(ent.Sum(admetrics.FieldLeads), "sum_leads"),
			ent.As(ent.Sum(admetrics.FieldConversions), "sum_conversions")).
		Scan(ctx, &totals); err != nil || len(totals) == 0 {
		return ""
	}
	tot := totals[0]
	if tot.Spend < minSpend {
		return ""
	}
	results := tot.Leads + tot.Convers
	switch {
	case results == 0 && tot.Spend >= 2*maxCPL:
		return fmt.Sprintf("it spent %.0f %s with no leads yet", tot.Spend, c.Currency)
	case results > 0 && tot.Spend/float64(results) > maxCPL:
		return fmt.Sprintf("each lead cost %.0f %s, above your limit of %.0f", tot.Spend/float64(results), c.Currency, maxCPL)
	}
	return ""
}

// minSpendFor is the tenant's minimum spend before judging ads (default defaultMinSpend).
func (a *AdInsights) minSpendFor(ctx context.Context, c *ent.Campaign) float64 {
	if t, err := a.db.Tenant.Get(ctx, c.TenantID); err == nil {
		if v, _ := t.Metadata[tenantMinSpendKey].(float64); v > 0 {
			return v
		}
	}
	return defaultMinSpend
}
