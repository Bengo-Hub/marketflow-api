package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// UsageKindRow is one tenant's measured usage of one kind over a period: marketflow-ai's daily
// AI cost ledger (metric ai_cost_usd) summed by subscriptions-api (GET /s2s/usage/summary).
type UsageKindRow struct {
	TenantID string  `json:"tenant_id"`
	Kind     string  `json:"kind"`
	Value    float64 `json:"value"` // USD for ai_cost_usd
	Count    float64 `json:"count"` // units of the kind (chat turns, scripts, media jobs)
}

// UsageByKind reads a measured metric per tenant and kind for [from, to), with the service key.
func (c *Client) UsageByKind(ctx context.Context, metric, service string, from, to time.Time) ([]UsageKindRow, error) {
	if c == nil || c.cfg.ServiceURL == "" {
		return nil, fmt.Errorf("subscriptions: not configured")
	}
	q := url.Values{"metric": {metric}, "service": {service}, "from": {from.UTC().Format(time.RFC3339)}, "to": {to.UTC().Format(time.RFC3339)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.ServiceURL+"/api/v1/s2s/usage/summary?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.cfg.APIKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("subscriptions usage summary: status %d", resp.StatusCode)
	}
	var body struct {
		Rows []UsageKindRow `json:"rows"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return nil, err
	}
	return body.Rows, nil
}

// ServicePlans lists a service's active plans with their prices and limits (GET /api/v1/plans,
// public), for the platform margin check.
func (c *Client) ServicePlans(ctx context.Context, service string) ([]PlanSnapshot, error) {
	if c == nil || c.cfg.ServiceURL == "" {
		return nil, fmt.Errorf("subscriptions: not configured")
	}
	var body struct {
		Data []struct {
			PlanCode   string         `json:"planCode"`
			BasePrice  float64        `json:"basePrice"`
			Currency   string         `json:"currency"`
			TierOrder  int            `json:"tierOrder"`
			TierLimits map[string]any `json:"tierLimits"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/v1/plans?active=true&limit=100&service="+url.QueryEscape(service), &body); err != nil {
		return nil, err
	}
	out := make([]PlanSnapshot, 0, len(body.Data))
	for _, p := range body.Data {
		s := PlanSnapshot{Code: p.PlanCode, BasePrice: p.BasePrice, Currency: p.Currency, Limits: map[string]int{}}
		for k, v := range p.TierLimits {
			if n, ok := v.(float64); ok {
				s.Limits[k] = int(n)
			}
		}
		out = append(out, s)
	}
	return out, nil
}
