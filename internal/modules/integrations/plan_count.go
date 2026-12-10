package integrations

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
)

// LimitKey is the plan limit on connected integrations (subscriptions-api tier_limits).
const LimitKey = "max_integrations"

// countedProviders are the connections that count toward max_integrations: one each, however
// many Pages, channels or ad accounts it brings.
var countedProviders = []string{providerGoogleCalendar, "meta_ads", "tiktok_ads", providerYouTube, providerGoogleAds, providerTikTok, providerTikTokBusiness}

// AuthorizeProviders maps each /integrations/{route}/authorize route to the provider it connects.
var AuthorizeProviders = map[string]string{
	"google": providerGoogleCalendar, "meta": "meta_ads", "tiktok": "tiktok_ads",
	"tiktok-creator": providerTikTok, "youtube": providerYouTube, "google-ads": providerGoogleAds,
	"tiktok-accounts": providerTikTokBusiness,
}

// ConnectedProviders is the set of counted providers the tenant has connected: tenant provider
// settings that are active, and accounts that are not revoked (YouTube, TikTok posting and Google
// Ads keep no settings of their own). Two small indexed queries.
func ConnectedProviders(ctx context.Context, db *ent.Client, tenantID uuid.UUID) (map[string]bool, error) {
	out := map[string]bool{}
	types, err := db.ProviderSetting.Query().
		Where(providersetting.TenantIDEQ(tenantID.String()), providersetting.IsActiveEQ(true),
			providersetting.ProviderTypeIn(countedProviders...)).
		GroupBy(providersetting.FieldProviderType).Strings(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range types {
		out[t] = true
	}
	accts, err := db.ConnectedAccount.Query().
		Where(connectedaccount.TenantID(tenantID), connectedaccount.StatusNEQ("revoked")).
		Select(connectedaccount.FieldPlatform, connectedaccount.FieldAccountType).
		All(ctx)
	if err != nil {
		return nil, err
	}
	counted := map[string]bool{}
	for _, p := range countedProviders {
		counted[p] = true
	}
	for _, a := range accts {
		if p := providerOf(a); counted[p] {
			out[p] = true
		}
	}
	return out, nil
}

// CountConnected counts the tenant's connected integrations (the max_integrations counter).
func CountConnected(ctx context.Context, db *ent.Client, tenantID uuid.UUID) (int, error) {
	m, err := ConnectedProviders(ctx, db, tenantID)
	return len(m), err
}

// IsConnected reports whether the tenant already has provider connected, so a reconnect is never
// held by the limit. An error counts as connected (fail open).
func IsConnected(ctx context.Context, db *ent.Client, tenantID uuid.UUID, provider string) bool {
	m, err := ConnectedProviders(ctx, db, tenantID)
	return err != nil || m[provider]
}
