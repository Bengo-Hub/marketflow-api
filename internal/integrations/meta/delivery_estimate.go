package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// AudienceSize is how many people a month Meta counts in an ad set's audience.
type AudienceSize struct {
	Low   int64 `json:"estimate_mau_lower_bound"`
	High  int64 `json:"estimate_mau_upper_bound"`
	Ready bool  `json:"estimate_ready"`
}

// AudienceSize reads GET /act_{id}/delivery_estimate for a goal (CONVERSATIONS, LINK_CLICKS,
// LEAD_GENERATION) and the area and age the ad set will use. Meta took the daily reach curve
// (daily_outcomes_curve) and estimate_dau out of every version on 2026-10-27, so the size of the
// audience is all it still says before an ad runs. Not Ready means Meta has no number for it.
func (c *Client) AudienceSize(ctx context.Context, token, actID, goal string, countries []string, cities []GeoCity, ageMin int) (AudienceSize, error) {
	if len(countries) == 0 {
		countries = []string{"KE"}
	}
	target := map[string]any{"geo_locations": geoLocations(countries, cities)}
	if ageMin > 0 {
		target["age_min"] = ageMin
	}
	spec, err := json.Marshal(target)
	if err != nil {
		return AudienceSize{}, err
	}
	q := url.Values{"optimization_goal": {goal}, "targeting_spec": {string(spec)}, "access_token": {token}}
	var out struct {
		Data []AudienceSize `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"/delivery_estimate?"+q.Encode(), &out); err != nil {
		return AudienceSize{}, fmt.Errorf("meta audience size: %w", err)
	}
	if len(out.Data) == 0 {
		return AudienceSize{}, nil
	}
	return out.Data[0], nil
}
