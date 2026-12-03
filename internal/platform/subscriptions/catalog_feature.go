package subscriptions

import (
	"context"
	"slices"
)

// FeatureInCatalog reports whether any public plan lists the feature code, so a code that the
// catalogue does not have yet can be told apart from one a tenant's plan leaves out. known is false
// when the plans could not be read. Both reads are cached (plans 15 minutes, each plan an hour).
func (c *Client) FeatureInCatalog(ctx context.Context, code string) (in, known bool) {
	plans, err := c.PublicPlans(ctx)
	if err != nil || len(plans) == 0 {
		return false, false
	}
	read := 0
	for _, p := range plans {
		snap := c.GetPlan(ctx, p.PlanCode)
		if snap == nil {
			continue
		}
		read++
		if slices.Contains(snap.Features, code) {
			return true, true
		}
	}
	return false, read > 0
}
