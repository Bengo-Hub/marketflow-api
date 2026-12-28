package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// What MarketFlow may change on an existing ad set (Marketing API, ad set reference and
// "Updating an ad set", read 2026-12-07, v27.0): the targeting spec is updatable, and a POST of
// targeting replaces the whole spec, so a change reads the current spec, edits only its own keys
// and sends the spec back. Automatic placements are the spec with no publisher_platforms and no
// *_positions; Advantage+ audience is targeting_automation.advantage_audience = 1, with age_max
// fixed at 65 and age_min a hard floor only up to 25 (targeting-expansion/advantage-audience,
// read 2026-12-01).

// PlacementKeys are the targeting keys of manual placements.
var PlacementKeys = []string{"publisher_platforms", "facebook_positions", "instagram_positions",
	"audience_network_positions", "messenger_positions", "threads_positions"}

// AdSet is an ad set with its targeting and its campaign's special ad categories.
type AdSet struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	CampaignID      string         `json:"campaign_id"`
	EffectiveStatus string         `json:"effective_status"`
	EndTime         string         `json:"end_time"`
	Targeting       map[string]any `json:"targeting"`
	Campaign        struct {
		Name                string   `json:"name"`
		SpecialAdCategories []string `json:"special_ad_categories"`
	} `json:"campaign"`
}

// Special reports an ad set of a special ad category (credit, employment, housing, politics),
// where Meta limits targeting and MarketFlow changes nothing.
func (s AdSet) Special() bool {
	for _, c := range s.Campaign.SpecialAdCategories {
		if c = strings.ToUpper(strings.TrimSpace(c)); c != "" && c != "NONE" {
			return true
		}
	}
	return false
}

// Ended reports an ad set whose end date has passed. Meta still lists it as ACTIVE, and refuses
// every change to its targeting.
func (s AdSet) Ended(now time.Time) bool {
	end, err := time.Parse("2006-01-02T15:04:05-0700", s.EndTime)
	return err == nil && end.Before(now)
}

// ActiveAdSets lists the ad sets Meta calls active (at most limit, up to 100), ended ones included
// (AdSet.Ended).
func (c *Client) ActiveAdSets(ctx context.Context, token, actID string, limit int) ([]AdSet, error) {
	if limit < 1 || limit > 100 {
		limit = 100
	}
	q := url.Values{"access_token": {token}, "limit": {strconv.Itoa(limit)}, "effective_status": {`["ACTIVE"]`},
		"fields": {"id,name,campaign_id,effective_status,end_time,targeting,campaign{name,special_ad_categories}"}}
	var out struct {
		Data []AdSet `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"/adsets?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta ad sets: %w", err)
	}
	return out.Data, nil
}

// AdSetTargeting reads one ad set's current targeting spec.
func (c *Client) AdSetTargeting(ctx context.Context, token, adSetID string) (map[string]any, error) {
	q := url.Values{"access_token": {token}, "fields": {"targeting"}}
	var out struct {
		Targeting map[string]any `json:"targeting"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(adSetID)+"?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta ad set targeting: %w", err)
	}
	if out.Targeting == nil {
		return nil, fmt.Errorf("meta ad set targeting: Meta returned no targeting")
	}
	return out.Targeting, nil
}

// UpdateAdSetTargeting replaces an ad set's targeting spec (POST /{adset_id}).
func (c *Client) UpdateAdSetTargeting(ctx context.Context, token, adSetID string, targeting map[string]any) error {
	if adSetID == "" || len(targeting) == 0 {
		return fmt.Errorf("meta ad set update: an ad set and its targeting are required")
	}
	spec := make(map[string]any, len(targeting))
	for k, v := range targeting {
		// Meta still returns this retired field on older ad sets and refuses it when it comes back.
		if k != "targeting_optimization" {
			spec[k] = v
		}
	}
	tj, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("meta ad set update: %w", err)
	}
	var out struct {
		Success bool `json:"success"`
	}
	form := url.Values{"access_token": {token}, "targeting": {string(tj)}}
	if err := c.postJSON(ctx, "/"+url.PathEscape(adSetID), form, &out); err != nil {
		return fmt.Errorf("meta ad set update: %w", err)
	}
	if !out.Success {
		return fmt.Errorf("meta ad set update: Meta did not confirm it")
	}
	return nil
}

// ManualPlacements reports a spec that names its placements.
func ManualPlacements(t map[string]any) bool {
	for _, k := range PlacementKeys {
		if _, ok := t[k]; ok {
			return true
		}
	}
	return false
}

// AdvantageAudienceOn reports a spec with Advantage+ audience on.
func AdvantageAudienceOn(t map[string]any) bool {
	ta, _ := t["targeting_automation"].(map[string]any)
	return number(ta["advantage_audience"]) == 1
}

// AgeMin is the spec's age_min (0 when unset).
func AgeMin(t map[string]any) int { return int(number(t["age_min"])) }

func number(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}
