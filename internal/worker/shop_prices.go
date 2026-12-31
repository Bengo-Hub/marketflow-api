package worker

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/flp/shop"
)

// ShopPrices reads the price list of every Forever store in use once a day, for the assistant's
// answers (flp/shop). A store that fails keeps its last prices until they are too old to be told.
type ShopPrices struct {
	db     *ent.Client
	reader shop.Reader
	logger *zap.Logger
	every  time.Duration
}

const (
	shopPricesEvery = 24 * time.Hour
	// shopPricesStores bounds the stores one run reads.
	shopPricesStores = 20
	// shopPricesBudget is the most time one store may take, waits included.
	shopPricesBudget = 6 * time.Minute
)

// NewShopPrices builds the job; it looks every hour and reads each store once per day.
func NewShopPrices(db *ent.Client, logger *zap.Logger) *ShopPrices {
	return &ShopPrices{db: db, logger: logger.Named("shop-prices"), every: time.Hour}
}

// Run reads at start and then every hour whatever store is due, until ctx ends. claim gives one
// replica a store for the period.
func (j *ShopPrices) Run(ctx context.Context, claim func(context.Context, string, time.Duration) bool) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		j.tick(ctx, claim)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (j *ShopPrices) tick(ctx context.Context, claim func(context.Context, string, time.Duration) bool) {
	stores, err := j.stores(ctx)
	if err != nil {
		j.logger.Warn("Forever stores in use not read", zap.Error(err))
		return
	}
	for _, store := range stores {
		if !claim(ctx, "marketflow:shop-prices:"+store, shopPricesEvery) {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, shopPricesBudget)
		n, err := j.reader.Refresh(sctx, j.db, store)
		cancel()
		switch {
		case errors.Is(err, shop.ErrNoPrices):
			j.logger.Warn("the store lists no prices", zap.String("store", store))
		case err != nil:
			j.logger.Error("store prices not fully read, earlier ones stay until they are too old",
				zap.String("store", store), zap.Int("read", n), zap.Error(err))
		default:
			j.logger.Info("store prices read", zap.String("store", store), zap.Int("products", n))
		}
	}
}

// stores are the Forever stores of the active distributors.
func (j *ShopPrices) stores(ctx context.Context) ([]string, error) {
	rows, err := j.db.Tenant.Query().
		Where(enttenant.BusinessTypeEqualFold("flp"), enttenant.StatusEQ("active")).
		Select(enttenant.FieldFlpStoreCode, enttenant.FieldCountry).All(ctx)
	if err != nil {
		return nil, err
	}
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range rows {
		s := flp.StoreCode(deref(t.FlpStoreCode), deref(t.Country))
		if !seen[s] && len(out) < shopPricesStores {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}
