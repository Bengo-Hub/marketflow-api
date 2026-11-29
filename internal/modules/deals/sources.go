package deals

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

// The price sources reuse the clients MarketFlow already has: the Creative Studio's offering
// picker (inventory-api items, pos-api promotions, the website's products, services and courses
// for the platform tenant, the tenant's own profile and brand offers) and subscriptions-api's
// public plans and credit bundles, which only the platform tenant sells.

// creditCatalogCurrency is the currency of subscriptions-api's credit catalogue: its contract
// names the field price_kes, so the data itself says KES.
const creditCatalogCurrency = "KES"

// OfferingSource lists the offering picker's matches. Their prices are in the tenant's currency.
func OfferingSource(o *creative.Offerings) PriceSource {
	if o == nil {
		return nil
	}
	return func(ctx context.Context, tenantID uuid.UUID, q string) ([]PriceOption, error) {
		list, err := o.Search(ctx, tenantID, q, 20)
		if errors.Is(err, creative.ErrOfferingsOff) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out := make([]PriceOption, 0, len(list))
		for _, off := range list {
			out = append(out, PriceOption{Source: off.Source, SourceID: off.SourceID, Kind: off.Type, Name: off.Name,
				Description: off.Description, CatalogPrice: off.Price})
		}
		return out, nil
	}
}

// platformOnly runs src only for the platform owner's tenant (platformSlug).
func platformOnly(db *ent.Client, platformSlug string, src PriceSource) PriceSource {
	if platformSlug == "" {
		return nil
	}
	return func(ctx context.Context, tenantID uuid.UUID, q string) ([]PriceOption, error) {
		t, err := db.Tenant.Get(ctx, tenantID)
		if err != nil || t.Slug != platformSlug {
			return nil, nil
		}
		return src(ctx, tenantID, q)
	}
}

// PlanSource lists subscriptions-api's public plans, one option per plan tier, for the platform
// tenant: a lead for the POS or MarketFlow is priced at the plan the user picks.
func PlanSource(db *ent.Client, sub *subscriptions.Client, platformSlug string) PriceSource {
	if sub == nil {
		return nil
	}
	return platformOnly(db, platformSlug, func(ctx context.Context, _ uuid.UUID, _ string) ([]PriceOption, error) {
		plans, err := sub.PublicPlans(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]PriceOption, 0, len(plans))
		for _, p := range plans {
			price := p.BasePrice
			o := PriceOption{Source: "plan", SourceID: p.PlanCode, Kind: "PLAN", Name: p.Name, Description: p.Description,
				Tier: strings.ToLower(p.BillingCycle), CatalogPrice: &price, CatalogCurrency: strings.ToUpper(p.Currency)}
			if p.ServiceTag != nil {
				o.Group = *p.ServiceTag
			}
			if p.SetupFee > 0 {
				o.Description = strings.TrimSpace(fmt.Sprintf("%s Setup fee %.0f %s once.", o.Description, p.SetupFee, o.CatalogCurrency))
			}
			out = append(out, o)
		}
		return out, nil
	})
}

// CreditBundleSource lists the credit packs and monthly credit tiers on sale (SMS, WhatsApp, AI
// credits), for the platform tenant. The price is converted to the deal's currency.
func CreditBundleSource(db *ent.Client, sub *subscriptions.Client, platformSlug string) PriceSource {
	if sub == nil {
		return nil
	}
	return platformOnly(db, platformSlug, func(ctx context.Context, _ uuid.UUID, _ string) ([]PriceOption, error) {
		services, err := sub.CreditCatalog(ctx)
		if err != nil {
			return nil, err
		}
		var out []PriceOption
		for _, s := range services {
			label := s.Label
			if label == "" {
				label = s.Service
			}
			for _, b := range s.Bundles {
				price := b.PriceKES
				out = append(out, PriceOption{Source: "credit_bundle", SourceID: s.Service + ":" + b.Code, Kind: "CREDIT_BUNDLE",
					Name: fmt.Sprintf("%s, %d credits", label, b.Units), Group: s.Service, Tier: "one off",
					CatalogPrice: &price, CatalogCurrency: creditCatalogCurrency})
			}
			for _, t := range s.Tiers {
				price := t.PriceKES
				name := t.Name
				if name == "" {
					name = t.Code
				}
				out = append(out, PriceOption{Source: "credit_bundle", SourceID: s.Service + ":" + t.Code, Kind: "CREDIT_TIER",
					Name: fmt.Sprintf("%s, %s", label, name), Group: s.Service, Tier: "monthly",
					CatalogPrice: &price, CatalogCurrency: creditCatalogCurrency})
			}
		}
		return out, nil
	})
}
