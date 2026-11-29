package main

import (
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/caarlos0/env/v11"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/config"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/dealpricing"
	"github.com/bengobox/marketflow-api/internal/modules/deals"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/fxrate"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

// leadDealPricingEnv is the part of the API's configuration the deal price sources read, from the
// same variables (MF_CROSS_*, MF_SUBSCRIPTIONS_*, MF_MONEY_*), so the worker needs no new settings.
type leadDealPricingEnv struct {
	Subscriptions config.SubscriptionsConfig `envPrefix:"MF_SUBSCRIPTIONS_"`
	CrossService  config.CrossServiceConfig  `envPrefix:"MF_CROSS_"`
	Money         config.MoneyConfig         `envPrefix:"MF_MONEY_"`
	InternalKey   string                     `env:"INTERNAL_SERVICE_KEY"`
}

// leadDealService is the lead service the hourly deal repair uses, with the same price sources as
// the API, so a deal it makes is prefilled from the catalogue (owner, 2026-11-29). When the
// settings cannot be read it falls back to a plain service: deals are still made, as quotes.
func leadDealService(db *ent.Client, rdb *redis.Client, platformTenant string, logger *zap.Logger) *leads.Service {
	svc := leads.NewService(db, logger)
	var e leadDealPricingEnv
	if err := env.Parse(&e); err != nil {
		logger.Warn("lead deal pricing settings not read; repaired deals are made as quotes", zap.Error(err))
		return svc
	}
	key := e.CrossService.InternalServiceKey
	if key == "" {
		key = e.InternalKey
	}
	if e.Subscriptions.APIKey == "" {
		e.Subscriptions.APIKey = e.InternalKey
	}
	var cache *sharedcache.Aside
	if rdb != nil {
		cache = sharedcache.New(rdb, logger)
	}
	off := dealpricing.Offerings(db, dealpricing.Options{
		InventoryURL: e.CrossService.InventoryURL, POSURL: e.CrossService.POSURL, InternalKey: key,
		PlatformTenant: platformTenant, Website: dealpricing.NewWebsite(e.CrossService.WebsiteURL, cache),
		Brand: marketingos.NewService(db, nil, logger),
	}, logger)
	subs := subscriptions.NewClient(subscriptions.Config{ServiceURL: e.Subscriptions.URL, APIKey: e.Subscriptions.APIKey})
	var convert deals.Converter
	if cache != nil {
		convert = fxrate.New(e.CrossService.TreasuryURL, key, platformTenant, cache).
			WithCachePolicy(e.Money.FXCacheTTL, e.Money.FXStaleFor).
			WithDefaults(fxrate.ParseDefaults(e.Money.FXDefaultKESPer)).ConvertForDisplay
	}
	ds := dealpricing.Wire(deals.NewService(db, logger), db, off, subs, platformTenant, convert)
	return svc.WithDealPricing(ds)
}
