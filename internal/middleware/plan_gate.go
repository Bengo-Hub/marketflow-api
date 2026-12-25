package middleware

import (
	"context"
	"fmt"
	"net/http"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// PlanCounter counts what a tenant already has against one plan limit (its live funnels for
// max_funnels, and so on).
type PlanCounter func(ctx context.Context, tenantID uuid.UUID) (int, error)

// PlanGate holds a create to the tenant's MarketFlow plan (owner, 2026-12-01: the platform
// owner's tenant gets every feature; every other tenant follows its plan's features and limits).
// Plan data is subscriptions-api's: HasFeature and Limit read the tenant's cached entitlement
// snapshot, which for the platform owner (an exempt tenant) lists every feature and no limits, so
// the owner passes without a rule of its own here. It works the same for a signed-in user, a
// platform service key acting for a tenant (the AI agent's tools) and a worker.
//
// Both checks fail open: an unreadable snapshot or a failed count never blocks a create.
type PlanGate struct {
	// HasFeature is subscriptions ConsumerHasFeature (exempt tenants pass, an outage passes).
	HasFeature func(ctx context.Context, tenantID, feature string) bool
	// Limit is subscriptions StrictLimit: n (-1 unlimited), whether the plan sets the key, and
	// whether the snapshot could be read.
	Limit func(ctx context.Context, tenantID, key string) (n int, has, known bool)
	// Count has one counter per limit key the gate enforces.
	Count  map[string]PlanCounter
	Logger *zap.Logger
}

// PlanUpgradePath is the page an owner is sent to for a bigger plan.
const PlanUpgradePath = "/settings/billing"

// planTenant is the tenant a request acts for: a signed-in user's own tenant (tenantCheck has
// already pinned the header to it), otherwise the X-Tenant-ID a service key acts for.
func planTenant(r *http.Request) string {
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil && !c.IsService && c.TenantID != "" {
		return c.TenantID
	}
	return r.Header.Get("X-Tenant-ID")
}

// Feature lets the request through when the tenant's plan includes any of codes, else answers
// the fleet's 403 feature_not_available body.
func (g *PlanGate) Feature(codes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantID := planTenant(r)
			if g == nil || g.HasFeature == nil || tenantID == "" || len(codes) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			for _, code := range codes {
				if g.HasFeature(r.Context(), tenantID, code) {
					next.ServeHTTP(w, r)
					return
				}
			}
			authclient.WriteFeatureLocked(w, codes[0], PlanUpgradePath)
		})
	}
}

// Room lets a create through while the tenant is under its plan's limitKey: a plan without the
// key, or with -1, is unlimited. At the limit it answers 402 usage_limit_exceeded with the limit
// and the count, the body the UI's limit-reached prompt reads.
func (g *PlanGate) Room(limitKey string) func(http.Handler) http.Handler {
	return g.RoomUnless(limitKey, nil)
}

// HasRoom is RoomUnless's decision for code that is not a request handler, such as a connect
// callback starting the next connection of a chain.
func (g *PlanGate) HasRoom(ctx context.Context, tenantID uuid.UUID, limitKey string, already func(ctx context.Context, tenantID uuid.UUID) bool) bool {
	room, _, _ := g.room(ctx, tenantID, limitKey, already)
	return room
}

// room says whether the tenant may add one more under limitKey, with the limit and the count when
// it may not. Anything unknown (no limit reader, a plan without the key, a failed count) allows.
func (g *PlanGate) room(ctx context.Context, tenantID uuid.UUID, limitKey string, already func(ctx context.Context, tenantID uuid.UUID) bool) (bool, int, int) {
	if g == nil || g.Limit == nil {
		return true, 0, 0
	}
	count, ok := g.Count[limitKey]
	if !ok {
		return true, 0, 0
	}
	if already != nil && already(ctx, tenantID) {
		return true, 0, 0
	}
	n, has, known := g.Limit(ctx, tenantID.String(), limitKey)
	if !known || !has || n < 0 {
		return true, 0, 0
	}
	used, err := count(ctx, tenantID)
	if err != nil {
		if g.Logger != nil {
			g.Logger.Warn("plan limit count failed, allowing", zap.String("limit", limitKey), zap.Error(err))
		}
		return true, 0, 0
	}
	return used < n, n, used
}

// RoomUnless is Room that lets the request through when already says the tenant has the thing
// (a reconnect of an integration it has, which takes no new slot).
func (g *PlanGate) RoomUnless(limitKey string, already func(ctx context.Context, tenantID uuid.UUID) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantID, err := uuid.Parse(planTenant(r))
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			room, n, used := g.room(r.Context(), tenantID, limitKey, already)
			if room {
				next.ServeHTTP(w, r)
				return
			}
			httpapi.JSON(w, http.StatusPaymentRequired, map[string]any{
				"code":         "usage_limit_exceeded",
				"error":        fmt.Sprintf("Your plan allows %d. Remove one or upgrade for more.", n),
				"metric":       limitKey,
				"limit":        n,
				"used":         used,
				"upgrade":      true,
				"upgrade_path": PlanUpgradePath,
			})
		})
	}
}
