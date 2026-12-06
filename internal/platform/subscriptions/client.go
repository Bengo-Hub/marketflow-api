package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Config holds configuration for the subscriptions S2S client.
type Config struct {
	ServiceURL     string
	APIKey         string
	RequestTimeout time.Duration
}

// Client interacts with subscriptions-api over S2S (internal-service-key auth).
// It is used by NATS event consumers — which carry a tenant_id but no user JWT —
// to gate optional, feature-specific cross-service data projections.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient constructs a subscriptions S2S client. A zero RequestTimeout defaults to 5s.
func NewClient(cfg Config) *Client {
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 5 * time.Second
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: cfg.RequestTimeout}}
}

// Entitlements is the tenant subscription snapshot returned by
// GET /api/v1/tenants/{id}/subscription. Only the fields needed for consumer
// gating are modelled; the endpoint returns these at the top level.
type Entitlements struct {
	Features []string `json:"features"`
	Status   string   `json:"status"`
	// PlanCode is the tenant's plan (its price is read with GetPlan for the free-use budget).
	PlanCode     string `json:"plan_code"`
	BillingMode  string `json:"billing_mode"`
	IsDemoBypass bool   `json:"is_demo_bypass"`
	// Exempt is subscriptions-api's exempt answer. With IsDemoBypass it marks the demo tenant
	// (the normal path); the older error-path answer carries IsDemoBypass without it, for the
	// platform owner too, so only the pair is read as the demo.
	Exempt bool `json:"exempt"`
	// Limits are the plan's numeric limits (chat_turns_daily, max_leads, ...).
	Limits map[string]int `json:"limits,omitempty"`
	// CurrentPeriodStart starts the tenant's billing period; period limits (max_leads) count from it.
	CurrentPeriodStart time.Time `json:"current_period_start"`
	// DemoPlan is the free plan laid over a demo snapshot (SetDemoPlan), "" when none was.
	DemoPlan string `json:"-"`
}

// PeriodStart is the start of the tenant's current billing period from the cached snapshot.
// ok is false when the snapshot could not be read or carries no period.
func (c *Client) PeriodStart(ctx context.Context, tenantID string) (at time.Time, ok bool) {
	if c == nil || tenantID == "" {
		return time.Time{}, false
	}
	e := c.cachedEntitlements(ctx, tenantID)
	if e == nil || e.CurrentPeriodStart.IsZero() {
		return time.Time{}, false
	}
	return e.CurrentPeriodStart, true
}

// GetEntitlements fetches the tenant's subscription snapshot from the S2S endpoint.
// Returns nil on any error so callers can fail open.
func (c *Client) GetEntitlements(ctx context.Context, tenantID string) *Entitlements {
	if c == nil || c.cfg.ServiceURL == "" || tenantID == "" {
		return nil
	}
	url := fmt.Sprintf("%s/api/v1/tenants/%s/subscription", c.cfg.ServiceURL, tenantID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	if c.cfg.APIKey != "" {
		req.Header.Set("X-API-Key", c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		warnRead(tenantID, 0, err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode != http.StatusNotFound { // 404 is a tenant without a subscription
			warnRead(tenantID, resp.StatusCode, nil)
		}
		return nil
	}
	var e Entitlements
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		warnRead(tenantID, resp.StatusCode, err)
		return nil
	}
	return &e
}

// readLogger gets the failed plan reads (SetLogger). Callers treat a failed read as "unknown" and
// carry on, so without a log line a wrong address went unseen for months.
var (
	readLogger   atomic.Pointer[zap.Logger]
	lastReadWarn atomic.Int64
)

// readWarnEvery spaces the warnings, so an outage is visible without one line per request.
const readWarnEvery = time.Minute

// SetLogger names the logger that failed plan reads go to.
func SetLogger(l *zap.Logger) { readLogger.Store(l) }

func warnRead(tenantID string, status int, err error) {
	l := readLogger.Load()
	if l == nil {
		return
	}
	now, last := time.Now().UnixNano(), lastReadWarn.Load()
	if now-last < int64(readWarnEvery) || !lastReadWarn.CompareAndSwap(last, now) {
		return
	}
	l.Warn("subscriptions-api plan read failed; plan features are unknown",
		zap.String("tenant_id", tenantID), zap.Int("status", status), zap.Error(err))
}

// entitlementCacheTTL bounds how long a tenant's entitlement snapshot is reused by
// event consumers. 60s absorbs event bursts without hammering subscriptions-api,
// while staying fresh enough that a plan change takes effect quickly.
const entitlementCacheTTL = 60 * time.Second

type cachedEntitlements struct {
	ent     *Entitlements
	fetched time.Time
}

var (
	entCacheMu sync.Mutex
	entCache   = map[string]cachedEntitlements{}
)

// ConsumerHasFeature reports whether a tenant is entitled to featureCode, for use by
// NATS event consumers that have a tenant_id but no user JWT. It mirrors the HTTP-layer
// gating contract:
//
//   - Demo-bypass and service-charge (PAYG) tenants are always allowed.
//   - Otherwise the feature must be present in the tenant's entitlement snapshot.
//
// It FAILS OPEN (returns true) when subscriptions-api is unreachable or the tenant has
// no snapshot, so a subscriptions-api outage never silently drops legitimate data sync.
// Results are cached per tenant for entitlementCacheTTL.
func (c *Client) ConsumerHasFeature(ctx context.Context, tenantID, featureCode string) bool {
	if c == nil || tenantID == "" {
		return true // not wired → fail open
	}
	e := c.cachedEntitlements(ctx, tenantID)
	if e == nil {
		return true // lookup failed → fail open
	}
	if e.Bypass() || e.BillingMode == "service_charge" {
		return true // exempt — mirror IsGatingExempt
	}
	for _, f := range e.Features {
		if f == featureCode {
			return true
		}
	}
	return false
}

// PlanStatus is the tenant's subscription status from the cached snapshot (ACTIVE, TRIAL ...;
// the demo and platform owner bypass answers ACTIVE). known is false when it could not be read.
func (c *Client) PlanStatus(ctx context.Context, tenantID string) (status string, known bool) {
	if c == nil || tenantID == "" {
		return "", false
	}
	e := c.cachedEntitlements(ctx, tenantID)
	if e == nil {
		return "", false
	}
	return e.Status, true
}

// Snapshot is the tenant's cached entitlements and when they were read; fresh reads them again.
// Nil when subscriptions-api cannot answer (the cached copy stays).
func (c *Client) Snapshot(ctx context.Context, tenantID string, fresh bool) (*Entitlements, time.Time) {
	if fresh {
		if e := c.GetEntitlements(ctx, tenantID); e != nil {
			if !c.applyDemoPlan(ctx, e) {
				return e, time.Now()
			}
			entCacheMu.Lock()
			entCache[tenantID] = cachedEntitlements{ent: e, fetched: time.Now()}
			entCacheMu.Unlock()
			return e, time.Now()
		}
		return nil, time.Time{}
	}
	e := c.cachedEntitlements(ctx, tenantID)
	if e == nil {
		return nil, time.Time{}
	}
	entCacheMu.Lock()
	defer entCacheMu.Unlock()
	return e, entCache[tenantID].fetched
}

func (c *Client) cachedEntitlements(ctx context.Context, tenantID string) *Entitlements {
	entCacheMu.Lock()
	if hit, ok := entCache[tenantID]; ok && time.Since(hit.fetched) < entitlementCacheTTL {
		entCacheMu.Unlock()
		return hit.ent
	}
	entCacheMu.Unlock()

	e := c.GetEntitlements(ctx, tenantID)
	if e == nil {
		return nil // do not cache failures — retry next event
	}
	if !c.applyDemoPlan(ctx, e) {
		return e // the demo's free plan could not be read: answer, but read it again next time
	}
	entCacheMu.Lock()
	entCache[tenantID] = cachedEntitlements{ent: e, fetched: time.Now()}
	entCacheMu.Unlock()
	return e
}

// StrictHasFeature is ConsumerHasFeature for a feature that waives a charge (paid_ads_launch): it
// FAILS CLOSED. Granted only when the tenant's snapshot lists the feature; an outage, a missing
// snapshot or a pay-as-you-go plan without the feature means not granted. The demo bypass does
// NOT grant it (owner, 2026-11-12: the public demo gets free plan features only); the platform
// owner's tenant needs no waiver because its credit charges are exempt in subscriptions-api.
func (c *Client) StrictHasFeature(ctx context.Context, tenantID, featureCode string) bool {
	if c == nil || tenantID == "" {
		return false
	}
	e := c.cachedEntitlements(ctx, tenantID)
	if e == nil {
		return false
	}
	for _, f := range e.Features {
		if f == featureCode {
			return true
		}
	}
	return false
}

// StrictLimit reads one numeric plan limit (max_autopilot_agents) the way StrictFeature reads a
// feature: known is false when the snapshot could not be read, and the caller must then refuse.
// has is false when the plan carries no such key. -1 means unlimited. The demo bypass grants
// nothing here either.
func (c *Client) StrictLimit(ctx context.Context, tenantID, key string) (n int, has, known bool) {
	if c == nil || tenantID == "" {
		return 0, false, false
	}
	e := c.cachedEntitlements(ctx, tenantID)
	if e == nil {
		return 0, false, false
	}
	n, has = e.Limits[key]
	return n, has, true
}

// StrictFeature is StrictHasFeature that also says whether the answer is definite. known is
// false when the snapshot could not be read (an outage, a timeout, a non-200 answer): the caller
// must not act on has then. The autopilot's veto window cancels waiting posts only on a definite
// "not included" (owner, 2026-11-14).
func (c *Client) StrictFeature(ctx context.Context, tenantID, featureCode string) (has, known bool) {
	if c == nil || tenantID == "" {
		return false, false
	}
	e := c.cachedEntitlements(ctx, tenantID)
	if e == nil {
		return false, false
	}
	for _, f := range e.Features {
		if f == featureCode {
			return true, true
		}
	}
	return false, true
}
