package integrations

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Search Console connection (growth plan Phase 6, owner 2026-12-07). The business signs in with the
// Google identity that owns its site in Search Console; MarketFlow asks for the webmasters scope
// only, so the Google Ads consent screen stays as it is. Each verified property becomes one
// ConnectedAccount row (refresh token as ciphertext, the same store as YouTube and Google Ads).
// It uses the platform Google Ads OAuth client: one Google Cloud project for every Google
// integration. Every plan may connect (sitemap and indexing are on every plan, decision 272); the
// search results view carries its own plan gate.

// providerSearchConsole is the provider type the integrations page and the disconnect route use.
const providerSearchConsole = "google_search_console"

// AccountSearchConsoleSite is one verified Search Console property.
const AccountSearchConsoleSite = "search_console_site"

// maxSearchConsoleSites caps how many properties one connect stores (an agency identity can reach
// hundreds; a business has one or two).
const maxSearchConsoleSites = 20

// searchConsoleAccounts keeps the properties the identity may use: an unverified user can neither
// submit a sitemap nor read results. Creator profiles (YouTube, X) are not websites and are left out.
func searchConsoleAccounts(sites []google.SCSite, tok google.Token, now time.Time) []account {
	out := make([]account, 0, len(sites))
	for _, s := range sites {
		if !s.Verified() || !google.IsWebsite(s.URL) {
			continue
		}
		if len(out) == maxSearchConsoleSites {
			break
		}
		out = append(out, account{
			Platform: PlatformGoogle, Type: AccountSearchConsoleSite, ExternalID: s.URL, DisplayName: siteLabel(s.URL),
			Token: tok.Access, Refresh: tok.Refresh, Scopes: tok.Scopes,
			Metadata: map[string]any{
				google.MetaAccessExpiresAt: now.Add(tok.ExpiresIn).UTC().Format(time.RFC3339),
				"permission":               s.Permission,
			},
		})
	}
	return out
}

// searchConsoleState marks a connect state as Search Console's. The shared Google client has one
// registered redirect, the Google Ads callback, which hands a marked state to
// SearchConsoleCallback. The mark needs no signature: each callback checks the scopes it was granted.
const searchConsoleState = "gsc."

// siteLabel is the property as a person reads it: "sc-domain:example.com" is example.com and a
// URL prefix property loses its scheme and last slash.
func siteLabel(site string) string {
	s := strings.TrimPrefix(site, "sc-domain:")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	return strings.TrimSuffix(s, "/")
}

// SearchConsoleAuthorize returns the Google consent URL for connecting Search Console.
// @Summary Start the Search Console connection for a tenant
// @Tags Integrations
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]string
// @Failure 503 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /integrations/search-console/authorize [get]
func (h *Handler) SearchConsoleAuthorize(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := h.resolveTenantID(r)
	if tenantID == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "no tenant context; pass X-Tenant-ID or X-Tenant-Slug", nil)
		return
	}
	c, _, err := google.LoadClient(r.Context(), h.db, h.keys, google.ProviderGoogleAds, google.ProviderGoogleAdsName)
	if err != nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "oauth_not_configured", "platform Google client not configured", nil)
		return
	}
	state, ok := h.issueStateOrFail(w, r, tenantID)
	if !ok {
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]string{"url": google.AuthCodeURL(c, []string{google.ScopeSearchConsole}, searchConsoleState+state)})
}

// SearchConsoleCallback exchanges the code, lists the verified properties and stores them. Google
// reaches it through GoogleAdsCallback (see searchConsoleState).
// @Summary Search Console OAuth callback
// @Tags Integrations
// @Produce html
// @Param code query string true "Authorization code"
// @Param state query string true "Signed state"
// @Router /integrations/search-console/callback [get]
func (h *Handler) SearchConsoleCallback(w http.ResponseWriter, r *http.Request) {
	const what = "search_console"
	ctx := r.Context()
	tenantID, userID, stErr := h.redeemState(w, r, strings.TrimPrefix(r.URL.Query().Get("state"), searchConsoleState))
	if stErr != nil {
		h.failConnect(w, r, what, tenantID, stateReason(stErr), stErr.Error())
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		h.failConnect(w, r, what, tenantID, "cancelled", r.URL.Query().Get("error"))
		return
	}
	if h.keys == nil || !h.keys.Configured(ctx) {
		h.failConnect(w, r, what, tenantID, "oauth_not_configured", "no encryption key configured")
		return
	}
	c, _, err := google.LoadClient(ctx, h.db, h.keys, google.ProviderGoogleAds, google.ProviderGoogleAdsName)
	if err != nil {
		h.failConnect(w, r, what, tenantID, "oauth_not_configured", err.Error())
		return
	}
	tok, err := h.googleOAuth.Exchange(ctx, c, code)
	if err != nil {
		h.failConnect(w, r, what, tenantID, "token_exchange_failed", err.Error())
		return
	}
	if tok.Refresh == "" {
		h.failConnect(w, r, what, tenantID, "no_refresh_token", "Google returned no refresh_token")
		return
	}
	if !google.HasScopes(tok.Scopes, []string{google.ScopeSearchConsole}) {
		h.dropFailedGrant(ctx, tenantID, tok.Refresh)
		h.failConnect(w, r, what, tenantID, "missing_scope", "granted: "+strings.Join(tok.Scopes, " "))
		return
	}
	sc := google.SearchConsole{Base: h.searchConsoleBase, HTTP: h.httpClient(), AccessToken: tok.Access}
	sites, err := sc.Sites(ctx)
	if err != nil {
		h.dropFailedGrant(ctx, tenantID, tok.Refresh)
		h.failConnect(w, r, what, tenantID, "account_read_failed", err.Error())
		return
	}
	accs := searchConsoleAccounts(sites, tok, time.Now())
	if len(accs) == 0 {
		h.dropFailedGrant(ctx, tenantID, tok.Refresh)
		h.failConnect(w, r, what, tenantID, "no_account", "this Google identity owns no verified Search Console property")
		return
	}
	if err := h.saveAccounts(ctx, tenantID, userID, accs); err != nil {
		h.failConnect(w, r, what, tenantID, "persist_failed", err.Error())
		return
	}
	q := "search_console=connected&account=" + url.QueryEscape(accs[0].DisplayName)
	http.Redirect(w, r, h.integrationsURL(ctx, tenantID, q), http.StatusFound)
}
