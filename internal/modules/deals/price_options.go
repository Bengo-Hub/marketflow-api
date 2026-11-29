package deals

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// PriceSource lists the options one owner prices for the tenant (inventory, the website, plans,
// credit bundles). It returns nil, nil when it has nothing for the tenant. An option with an empty
// CatalogCurrency is priced in the tenant's own currency.
type PriceSource func(ctx context.Context, tenantID uuid.UUID, q string) ([]PriceOption, error)

// Converter converts an amount between currencies (fxrate.Rates.ConvertForDisplay: treasury's
// rate, cached, else the configured default). A quote is an estimate, so the default is allowed.
type Converter func(ctx context.Context, amount float64, from, to string) (float64, error)

// WithPriceSources adds the sources a deal line can link to, asked in the order given.
func (s *Service) WithPriceSources(src ...PriceSource) *Service {
	for _, f := range src {
		if f != nil {
			s.sources = append(s.sources, f)
		}
	}
	return s
}

// WithConverter sets the currency converter for option prices and stage totals.
func (s *Service) WithConverter(c Converter) *Service {
	s.convert = c
	return s
}

// Platform settings (service_configs, a tenant row wins).
const (
	// PriceBudgetKey bounds how long the price sources are waited for ("3s").
	PriceBudgetKey = "deals.price_options_budget"
	// PriceBudgetDefault is PriceBudgetKey when nothing is set.
	PriceBudgetDefault = 3 * time.Second
	maxOptions         = 40
)

// Currency is the tenant's currency (its own choice, else its country's, else the platform's).
func (s *Service) Currency(ctx context.Context, tenantID uuid.UUID) string {
	return tenant.CurrencyOf(ctx, s.client, tenantID, tenant.PlatformCurrency)
}

// PriceBudget is how long the price sources are waited for (PriceBudgetKey, 200ms to 10s).
func (s *Service) PriceBudget(ctx context.Context, tenantID uuid.UUID) time.Duration {
	if d, ok := svcconfig.ParseDuration(svcconfig.Value(ctx, s.client, tenantID, PriceBudgetKey), 200*time.Millisecond, 10*time.Second); ok {
		return d
	}
	return PriceBudgetDefault
}

// PriceOptions lists what the tenant prices matching q, with each price converted to currency
// (the tenant's when empty). Sources are asked at once within the budget; one that fails or is
// slow is left out. Options without a price are kept, so an uncosted service is still linked.
func (s *Service) PriceOptions(ctx context.Context, tenantID uuid.UUID, q, currency string) ([]PriceOption, string, error) {
	own := s.Currency(ctx, tenantID)
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if !tenant.IsSupportedCurrency(currency) {
		currency = own
	}
	if len(s.sources) == 0 {
		return []PriceOption{}, currency, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.PriceBudget(ctx, tenantID))
	defer cancel()
	type answer struct {
		i    int
		list []PriceOption
	}
	results := make([][]PriceOption, len(s.sources))
	done := make(chan answer, len(s.sources)) // buffered: a late source never blocks
	for i, src := range s.sources {
		go func(i int, src PriceSource) {
			list, err := src(ctx, tenantID, q)
			if err != nil {
				s.logger.Debug("deal price source unavailable", zap.Int("source", i), zap.Error(err))
			}
			done <- answer{i, list}
		}(i, src)
	}
	// A slow source's late answer is dropped.
wait:
	for range s.sources {
		select {
		case a := <-done:
			results[a.i] = a.list
		case <-ctx.Done():
			break wait
		}
	}
	seen := map[string]bool{}
	out := []PriceOption{}
	needle := strings.ToLower(strings.TrimSpace(q))
	for i := range s.sources {
		for _, o := range results[i] {
			if strings.TrimSpace(o.Name) == "" {
				continue
			}
			if needle != "" && !strings.Contains(strings.ToLower(o.Name+" "+o.Tier+" "+o.Group), needle) && !strings.Contains(strings.ToLower(o.SourceID), needle) {
				continue
			}
			key := o.Source + "|" + o.SourceID + "|" + o.Tier
			if seen[key] {
				continue
			}
			seen[key] = true
			if o.CatalogCurrency == "" {
				o.CatalogCurrency = own
			}
			o.Currency = currency
			o.UnitPrice = s.toCurrency(ctx, o.CatalogPrice, o.CatalogCurrency, currency)
			out = append(out, o)
			if len(out) == maxOptions {
				return out, currency, nil
			}
		}
	}
	return out, currency, nil
}

// toCurrency converts a price; nil when there is none or no rate.
func (s *Service) toCurrency(ctx context.Context, price *float64, from, to string) *float64 {
	if price == nil {
		return nil
	}
	if strings.EqualFold(from, to) {
		v := round2(*price)
		return &v
	}
	if s.convert == nil {
		return nil
	}
	v, err := s.convert(ctx, *price, from, to)
	if err != nil {
		return nil
	}
	v = round2(v)
	return &v
}

// StageTotal is one stage's open deals: how many, their value in the tenant's currency, and how
// many still need a quote.
type StageTotal struct {
	StageID    uuid.UUID `json:"stage_id"`
	Count      int       `json:"count"`
	Total      float64   `json:"total"`
	Currency   string    `json:"currency"`
	NeedsQuote int       `json:"needs_quote"`
	// Unconverted counts deals in another currency with no rate; their value is left out.
	Unconverted int `json:"unconverted,omitempty"`
}

// StageTotals sums a pipeline's deals of a status per stage, in the tenant's currency.
func (s *Service) StageTotals(ctx context.Context, tenantID, pipelineID uuid.UUID, status string) ([]StageTotal, error) {
	if status == "" {
		status = "open"
	}
	cur := s.Currency(ctx, tenantID)
	type counted struct {
		StageID uuid.UUID `json:"stage_id"`
		Count   int       `json:"count"`
	}
	var rows []struct {
		StageID  uuid.UUID `json:"stage_id"`
		Currency string    `json:"currency"`
		Sum      float64   `json:"sum"`
		Count    int       `json:"count"`
	}
	var counts, quotes []counted
	base := s.client.Deal.Query().Where(deal.TenantID(tenantID), deal.PipelineID(pipelineID), deal.StatusEQ(status))
	if err := base.Clone().GroupBy(deal.FieldStageID).Aggregate(ent.Count()).Scan(ctx, &counts); err != nil {
		return nil, fmt.Errorf("deal totals: %w", err)
	}
	// Only valued deals are summed, so a stage of unquoted deals never sums NULL.
	if err := base.Clone().Where(deal.ValueGT(0)).GroupBy(deal.FieldStageID, deal.FieldCurrency).
		Aggregate(ent.Sum(deal.FieldValue), ent.Count()).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("deal totals: %w", err)
	}
	if err := base.Clone().Where(deal.Or(deal.ValueIsNil(), deal.ValueLTE(0))).GroupBy(deal.FieldStageID).
		Aggregate(ent.Count()).Scan(ctx, &quotes); err != nil {
		return nil, fmt.Errorf("deal totals: %w", err)
	}
	by := map[uuid.UUID]*StageTotal{}
	get := func(id uuid.UUID) *StageTotal {
		if t, ok := by[id]; ok {
			return t
		}
		t := &StageTotal{StageID: id, Currency: cur}
		by[id] = t
		return t
	}
	for _, c := range counts {
		get(c.StageID).Count = c.Count
	}
	for _, r := range rows {
		t := get(r.StageID)
		v := s.toCurrency(ctx, &r.Sum, r.Currency, cur)
		if v == nil {
			t.Unconverted += r.Count
			continue
		}
		t.Total = round2(t.Total + *v)
	}
	for _, q := range quotes {
		get(q.StageID).NeedsQuote += q.Count
	}
	out := make([]StageTotal, 0, len(by))
	for _, t := range by {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StageID.String() < out[j].StageID.String() })
	return out, nil
}
