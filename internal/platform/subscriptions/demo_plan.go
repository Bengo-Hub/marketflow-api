package subscriptions

import (
	"context"
	"sync/atomic"
)

// demoPlan is the free plan the public demo tenant follows (DEMO_PLAN_CODE), "" for none.
var demoPlan atomic.Value

// SetDemoPlan names the free plan the demo tenant follows everywhere the cached snapshot is read
// (owner, 2026-12-02: the demo gets the Free plan). subscriptions-api marks the demo's exempt
// answer is_demo_bypass; its features and limits are then replaced by this plan's, so plan gates,
// ad levels, library limits and the plan's counted limits hold it like a free tenant. The
// platform owner's own tenant is exempt without the mark and keeps everything.
func SetDemoPlan(code string) { demoPlan.Store(code) }

func demoPlanCode() string {
	s, _ := demoPlan.Load().(string)
	return s
}

// Bypass reports whether the snapshot grants everything: the demo mark with no free plan applied
// (no DEMO_PLAN_CODE, or the plan could not be read).
func (e *Entitlements) Bypass() bool {
	return e != nil && e.IsDemoBypass && e.DemoPlan == ""
}

// applyDemoPlan lays the demo plan's features and limits over a demo snapshot. ok is false when a
// demo snapshot could not get its plan just now (it is then not cached, so the next read retries).
func (c *Client) applyDemoPlan(ctx context.Context, e *Entitlements) (ok bool) {
	code := demoPlanCode()
	if e == nil || !e.IsDemoBypass || !e.Exempt || code == "" || e.DemoPlan != "" {
		return true
	}
	p := c.GetPlan(ctx, code)
	if p == nil {
		return false
	}
	e.Features = append([]string(nil), p.Features...)
	e.Limits = make(map[string]int, len(p.Limits))
	for k, v := range p.Limits {
		e.Limits[k] = v
	}
	e.DemoPlan = p.Code
	if e.DemoPlan == "" {
		e.DemoPlan = code
	}
	return true
}
