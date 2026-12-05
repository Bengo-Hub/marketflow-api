package creative

import (
	"context"
	"sync"
	"time"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
)

// Free stock photo keys (owner, 2026-12-05): Pexels and Unsplash keys are set in the platform's
// Providers page (provider type "stock", names "pexels" and "unsplash", key "api_key", encrypted
// at rest), the same way as every other provider; the PEXELS_API_KEY and UNSPLASH_ACCESS_KEY env
// values stay as the fallback. A saved key takes effect within five minutes, without a restart.

// StockProviderType is the provider type of the stock photo keys in provider settings.
const StockProviderType = "stock"

// stockKeysTTL is how long a read key is kept before it is read again.
const stockKeysTTL = 5 * time.Minute

// SavedStockKeys reads the saved stock keys, cached per provider; a failed read keeps the last
// value (or none), so a database blip never turns stock photos off for long.
func SavedStockKeys(db *ent.Client, keys *encryption.KeyProvider) func(provider string) string {
	type entry struct {
		val string
		at  time.Time
	}
	var mu sync.Mutex
	cache := map[string]entry{}
	return func(provider string) string {
		mu.Lock()
		defer mu.Unlock()
		if e, ok := cache[provider]; ok && time.Since(e.at) < stockKeysTTL {
			return e.val
		}
		val := cache[provider].val
		if db != nil && keys != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			row, err := db.ProviderSetting.Query().
				Where(providersetting.TenantIDEQ("platform"), providersetting.ProviderTypeEQ(StockProviderType),
					providersetting.ProviderNameEQ(provider), providersetting.KeyEQ("api_key"), providersetting.IsActiveEQ(true)).
				Only(ctx)
			switch {
			case err == nil:
				if v, derr := keys.SettingValue(ctx, db, row); derr == nil {
					val = v
				}
			case ent.IsNotFound(err):
				val = ""
			}
		}
		cache[provider] = entry{val: val, at: time.Now()}
		return val
	}
}
