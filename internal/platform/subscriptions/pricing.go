package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// PublicPlan is a public subscription plan with its price, as GET /api/v1/plans lists it.
type PublicPlan struct {
	PlanCode     string  `json:"planCode"`
	Name         string  `json:"name"`
	Description  string  `json:"description"`
	BillingCycle string  `json:"billingCycle"`
	BasePrice    float64 `json:"basePrice"`
	SetupFee     float64 `json:"setupFee"`
	Currency     string  `json:"currency"`
	TierOrder    int     `json:"tierOrder"`
	IsPublic     bool    `json:"isPublic"`
	ServiceTag   *string `json:"serviceTag,omitempty"`
}

// CreditBundle is one credit pack or monthly credit tier of a metered service.
type CreditBundle struct {
	Code         string  `json:"code"`
	Name         string  `json:"name,omitempty"`
	Units        int64   `json:"units,omitempty"`
	MonthlyUnits int64   `json:"monthly_units,omitempty"`
	PriceKES     float64 `json:"price_kes"`
}

// CreditService is a metered service (SMS, WhatsApp, AI credits) and what can be bought of it, as
// GET /api/v1/credits/catalog lists it.
type CreditService struct {
	Service string         `json:"service"`
	Label   string         `json:"label"`
	Bundles []CreditBundle `json:"bundles"`
	Tiers   []CreditBundle `json:"tiers"`
	// Currency is the currency of every price in the list, as the catalog states it
	// (subscriptions-api billing.CreditCurrency); DefaultCreditCurrency when it does not say.
	Currency string `json:"-"`
}

// DefaultCreditCurrency is used only when the catalog does not state its currency (an older
// subscriptions-api); its price fields are named price_kes.
const DefaultCreditCurrency = "KES"

// pricingCacheTTL: plans and bundles change with a seed or an admin edit, not by the minute.
const pricingCacheTTL = 15 * time.Minute

var (
	pricingMu    sync.Mutex
	plansCache   []PublicPlan
	plansAt      time.Time
	creditsCache []CreditService
	creditsAt    time.Time
)

// PublicPlans lists the active public plans with their prices, cached for 15 minutes. Failures are
// not cached.
func (c *Client) PublicPlans(ctx context.Context) ([]PublicPlan, error) {
	if c == nil || c.cfg.ServiceURL == "" {
		return nil, fmt.Errorf("subscriptions-api is not configured")
	}
	pricingMu.Lock()
	if plansCache != nil && time.Since(plansAt) < pricingCacheTTL {
		out := plansCache
		pricingMu.Unlock()
		return out, nil
	}
	pricingMu.Unlock()
	var body struct {
		Data []PublicPlan `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/v1/plans?active=true&limit=100", &body); err != nil {
		return nil, err
	}
	out := make([]PublicPlan, 0, len(body.Data))
	for _, p := range body.Data {
		if p.IsPublic && p.Name != "" {
			out = append(out, p)
		}
	}
	pricingMu.Lock()
	plansCache, plansAt = out, time.Now()
	pricingMu.Unlock()
	return out, nil
}

// CreditCatalog lists the credit bundles and tiers on sale, cached for 15 minutes.
func (c *Client) CreditCatalog(ctx context.Context) ([]CreditService, error) {
	if c == nil || c.cfg.ServiceURL == "" {
		return nil, fmt.Errorf("subscriptions-api is not configured")
	}
	pricingMu.Lock()
	if creditsCache != nil && time.Since(creditsAt) < pricingCacheTTL {
		out := creditsCache
		pricingMu.Unlock()
		return out, nil
	}
	pricingMu.Unlock()
	var body struct {
		Services []CreditService `json:"services"`
		Currency string          `json:"currency"`
	}
	if err := c.getJSON(ctx, "/api/v1/credits/catalog", &body); err != nil {
		return nil, err
	}
	if body.Services == nil {
		body.Services = []CreditService{}
	}
	cur := strings.ToUpper(strings.TrimSpace(body.Currency))
	if cur == "" {
		cur = DefaultCreditCurrency
	}
	for i := range body.Services {
		body.Services[i].Currency = cur
	}
	pricingMu.Lock()
	creditsCache, creditsAt = body.Services, time.Now()
	pricingMu.Unlock()
	return body.Services, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.ServiceURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("subscriptions %s: status %d", path, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
}
