package leads

import (
	"context"
	"math/rand/v2"
	"strconv"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// A lead that arrives with an ad click id (gclid) but no campaign (a booking or a funnel visit
// without utm tags) is matched to its campaign after capture, by asking the ad platform which
// campaign the click belongs to (owner report 2026-12-01). The platform shows a click only some
// time after it happened, so the sweep retries with exponential backoff, jitter and a cap, and
// gives up after a bounded number of tries. Every capture path goes through Capture, so every
// lead with a click id is picked up here, old ones too (the window is the backfill).

// Lead metadata keys of the attribution.
const (
	MetaAdCampaign  = "ad_campaign"     // what the click resolved to (adcampaigns.ClickMatch)
	MetaClickLookup = "ad_click_lookup" // {attempts, next_at, gave_up, last_error}
	ClickPlatformG  = "google"
)

// service_config keys (platform row, a tenant row overrides) and their fallbacks.
const (
	KeyAttributionWindow   = "leads.attribution.window"       // how far back leads are looked at; default 30 days
	KeyAttributionAttempts = "leads.attribution.max_attempts" // tries before giving up; default 8
	KeyAttributionBase     = "leads.attribution.backoff_base" // first wait; default 10m
	KeyAttributionCap      = "leads.attribution.backoff_cap"  // longest wait; default 12h

	defaultAttributionWindow   = 30 * 24 * time.Hour
	defaultAttributionAttempts = 8
	defaultAttributionBase     = 10 * time.Minute
	defaultAttributionCap      = 12 * time.Hour
	attributionBatch           = 200
)

// AdClick is the campaign a click resolved to.
type AdClick struct {
	Platform   string
	AccountID  string
	ExternalID string
	Name       string
	// CampaignID is the MarketFlow campaign record that launched it, uuid.Nil when none.
	CampaignID uuid.UUID
}

// ClickResolver finds the campaign of a click id captured at `at`; found is false when the platform
// does not know the click (yet), err when it could not be asked.
type ClickResolver func(ctx context.Context, tenantID uuid.UUID, gclid string, at time.Time) (AdClick, bool, error)

// attributionPolicy is the retry policy of one tenant.
type attributionPolicy struct {
	window      time.Duration
	maxAttempts int
	base, cap   time.Duration
}

func loadAttributionPolicy(ctx context.Context, db *ent.Client, tid uuid.UUID) attributionPolicy {
	p := attributionPolicy{
		window: svcconfig.Duration(ctx, db, tid, KeyAttributionWindow, defaultAttributionWindow, time.Hour, 90*24*time.Hour),
		base:   svcconfig.Duration(ctx, db, tid, KeyAttributionBase, defaultAttributionBase, time.Minute, 24*time.Hour),
		cap:    svcconfig.Duration(ctx, db, tid, KeyAttributionCap, defaultAttributionCap, time.Minute, 7*24*time.Hour),
	}
	p.maxAttempts = defaultAttributionAttempts
	if n, err := strconv.Atoi(svcconfig.Value(ctx, db, tid, KeyAttributionAttempts)); err == nil && n >= 1 && n <= 30 {
		p.maxAttempts = n
	}
	if p.cap < p.base {
		p.cap = p.base
	}
	return p
}

// clickBackoff is the wait after the n-th failed try (n >= 1): base doubling to cap, plus up to
// 20% jitter so many leads do not ask again in step.
func clickBackoff(n int, base, cap time.Duration, jitter func(int64) int64) time.Duration {
	d := base
	for i := 1; i < n && d < cap; i++ {
		d *= 2
	}
	if d > cap {
		d = cap
	}
	return d + time.Duration(jitter(int64(d/5)+1))
}

// ResolveAdClicks runs one sweep: each lead with a gclid, no resolved campaign, not given up and
// due, is looked up once. It returns how many were resolved.
func (s *Service) ResolveAdClicks(ctx context.Context, resolve ClickResolver, now time.Time) (int, error) {
	return s.resolveAdClicks(ctx, resolve, now, func(n int64) int64 { return rand.Int64N(n) })
}

func (s *Service) resolveAdClicks(ctx context.Context, resolve ClickResolver, now time.Time, jitter func(int64) int64) (int, error) {
	if resolve == nil {
		return 0, nil
	}
	// The widest window a tenant may set bounds the read; each tenant's own window is checked below.
	rows, err := s.client.Lead.Query().Where(lead.CreatedAtGTE(now.Add(-90*24*time.Hour)), func(sel *entsql.Selector) {
		sel.Where(entsql.And(
			sqljson.HasKey(lead.FieldMetadata, sqljson.Path("gclid")),
			entsql.Not(sqljson.HasKey(lead.FieldMetadata, sqljson.Path(MetaAdCampaign))),
			// gave_up is only ever written as true; a key test stays true for a lead never tried
			// (a value test would be NULL there and drop it).
			entsql.Not(sqljson.HasKey(lead.FieldMetadata, sqljson.Path(MetaClickLookup, "gave_up"))),
			// Only what is due. Leads still waiting, or past their tenant's window, used to fill
			// the batch from the oldest end and keep newer ones out.
			entsql.Or(
				entsql.Not(sqljson.HasKey(lead.FieldMetadata, sqljson.Path(MetaClickLookup, "next_at"))),
				sqljson.ValueLTE(lead.FieldMetadata, now.UTC().Format(time.RFC3339), sqljson.Path(MetaClickLookup, "next_at")),
			),
		))
	}).Order(ent.Desc(lead.FieldCreatedAt)).Limit(attributionBatch).All(ctx)
	if err != nil {
		return 0, err
	}
	policies := map[uuid.UUID]attributionPolicy{}
	resolved := 0
	for _, l := range rows {
		p, ok := policies[l.TenantID]
		if !ok {
			p = loadAttributionPolicy(ctx, s.client, l.TenantID)
			policies[l.TenantID] = p
		}
		if l.CreatedAt.Before(now.Add(-p.window)) {
			continue
		}
		look, _ := l.Metadata[MetaClickLookup].(map[string]any)
		if next, _ := look["next_at"].(string); next != "" {
			if t, err := time.Parse(time.RFC3339, next); err == nil && now.Before(t) {
				continue
			}
		}
		gclid, _ := l.Metadata["gclid"].(string)
		click, found, rerr := resolve(ctx, l.TenantID, gclid, l.CreatedAt)
		if found {
			if err := s.applyAdClick(ctx, l, click, now); err != nil {
				s.logger.Warn("ad click not saved on lead", zap.String("lead", l.ID.String()), zap.Error(err))
				continue
			}
			resolved++
			continue
		}
		attempts := 1
		if n, ok := look["attempts"].(float64); ok {
			attempts = int(n) + 1
		}
		state := map[string]any{"attempts": attempts}
		if rerr != nil {
			state["last_error"] = truncateErr(rerr.Error())
		}
		if attempts >= p.maxAttempts {
			state["gave_up"] = true
			s.logger.Info("ad click not resolved, giving up", zap.String("lead", l.ID.String()), zap.Int("attempts", attempts))
		} else {
			state["next_at"] = now.Add(clickBackoff(attempts, p.base, p.cap, jitter)).UTC().Format(time.RFC3339)
		}
		// The lead was read before the ad platform was asked, so only this key is written.
		set, err := metakeys.Set(map[string]any{MetaClickLookup: state})
		if err == nil {
			err = s.client.Lead.UpdateOneID(l.ID).Modify(set).Exec(ctx)
		}
		if err != nil {
			s.logger.Warn("ad click lookup state not saved", zap.String("lead", l.ID.String()), zap.Error(err))
		}
	}
	return resolved, nil
}

// applyAdClick keeps the click's campaign on the lead: metadata.ad_campaign, the campaign record
// when MarketFlow launched it, and the utm columns when the visit had none (google / cpc / name).
func (s *Service) applyAdClick(ctx context.Context, l *ent.Lead, c AdClick, now time.Time) error {
	ac := map[string]any{"platform": c.Platform, "account_id": c.AccountID, "external_id": c.ExternalID,
		"name": c.Name, "resolved_at": now.UTC().Format(time.RFC3339)}
	set, err := metakeys.Set(map[string]any{MetaAdCampaign: ac, MetaClickLookup: nil})
	if err != nil {
		return err
	}
	u := s.client.Lead.UpdateOneID(l.ID).Modify(set)
	if l.CampaignID == nil && c.CampaignID != uuid.Nil {
		u.SetCampaignID(c.CampaignID)
	}
	empty := func(p *string) bool { return p == nil || *p == "" }
	if empty(l.UtmSource) && empty(l.UtmMedium) && empty(l.UtmCampaign) {
		u.SetUtmSource(c.Platform).SetUtmMedium("cpc")
		if c.Name != "" {
			u.SetUtmCampaign(c.Name)
		}
	}
	return u.Exec(ctx)
}

func truncateErr(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}
