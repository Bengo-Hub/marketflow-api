package integrations

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
)

// TikTok comments: the business connects its TikTok business account through the API for
// Business Accounts API, so comments on its organic videos reach the inbox and can be answered,
// hidden or deleted there (worker/tiktok_comments.go, inbox/tiktok.go). The connection is its own
// card (provider tiktok_accounts) beside posting (tiktok) and ads (tiktok_ads).
//
// It stays off until TikTok grants the Accounts API access (requested 2026-12-10) and the
// platform owner saves tiktok_accounts/oauth: until then authorize answers 503
// awaiting_tiktok_approval and the card stays hidden (it needs the platform config).

const (
	providerTikTokBusiness = tiktok.BusinessProviderType
	AccountTikTokBusiness  = tiktok.AccountBusiness
	connectTikTokBusiness  = "tiktok_accounts"
)

// tiktokBusinessAccount turns the grant and profile into the ConnectedAccount row.
func tiktokBusinessAccount(p tiktok.AccountProfile, tok tiktok.AccountToken, now time.Time) account {
	md := map[string]any{tiktok.MetaAccessExpiresAt: now.Add(tok.ExpiresIn).UTC().Format(time.RFC3339)}
	if tok.RefreshExpires > 0 {
		md[tiktok.MetaRefreshExpiresAt] = now.Add(tok.RefreshExpires).UTC().Format(time.RFC3339)
	}
	if p.AvatarURL != "" {
		md["picture_url"] = p.AvatarURL
	}
	if p.Username != "" {
		md[metaUsername] = p.Username
	}
	if tok.Scope != "" {
		md["granted_scope"] = tok.Scope
	}
	name := p.DisplayName
	if name == "" && p.Username != "" {
		name = "@" + p.Username
	}
	if name == "" {
		name = "TikTok business account"
	}
	return account{Platform: PlatformTikTok, Type: AccountTikTokBusiness, ExternalID: tok.OpenID, DisplayName: name,
		Token: tok.Access, Refresh: tok.Refresh, Metadata: md}
}

// TikTokBusinessAuthorize returns TikTok's account holder authorization URL with a signed state.
// @Summary Start the TikTok comments connection (API for Business Accounts API)
// @Tags Integrations
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]string
// @Failure 503 {object} httpapi.ErrorResponse "awaiting_tiktok_approval"
// @Security bearerAuth
// @Router /integrations/tiktok-accounts/authorize [get]
func (h *Handler) TikTokBusinessAuthorize(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := h.resolveTenantID(r)
	if tenantID == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant",
			"no tenant context; pass X-Tenant-ID or X-Tenant-Slug", nil)
		return
	}
	app, err := tiktok.LoadBusinessApp(r.Context(), h.db, h.keys)
	if err != nil {
		code := "oauth_not_configured"
		if errors.Is(err, tiktok.ErrBusinessNotConfigured) {
			code = "awaiting_tiktok_approval"
		}
		httpapi.Error(w, http.StatusServiceUnavailable, code,
			"TikTok comments are not available yet: TikTok has not approved MarketFlow's comment access", nil)
		return
	}
	state, ok := h.issueStateOrFail(w, r, tenantID)
	if !ok {
		return
	}
	u, err := tiktok.BusinessAuthCodeURL(app, state)
	if err != nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "oauth_not_configured", err.Error(), nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]string{"url": u})
}

// TikTokBusinessCallback trades the auth_code for the account's tokens and stores the account.
// @Summary TikTok comments OAuth callback
// @Tags Integrations
// @Produce html
// @Param auth_code query string false "Authorization code (TikTok API for Business)"
// @Param code query string false "Authorization code (alternate name)"
// @Param state query string true "Signed state"
// @Router /integrations/tiktok-accounts/callback [get]
func (h *Handler) TikTokBusinessCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	tenantID, userID, stErr := h.redeemState(w, r, q.Get("state"))
	if stErr != nil {
		h.failConnect(w, r, connectTikTokBusiness, tenantID, stateReason(stErr), stErr.Error())
		return
	}
	code := q.Get("auth_code")
	if code == "" {
		code = q.Get("code")
	}
	if code == "" {
		h.failConnect(w, r, connectTikTokBusiness, tenantID, "cancelled", q.Get("error"))
		return
	}
	if h.keys == nil || !h.keys.Configured(ctx) {
		h.failConnect(w, r, connectTikTokBusiness, tenantID, "oauth_not_configured", "no encryption key configured")
		return
	}
	app, err := tiktok.LoadBusinessApp(ctx, h.db, h.keys)
	if err != nil {
		h.failConnect(w, r, connectTikTokBusiness, tenantID, "oauth_not_configured", err.Error())
		return
	}
	client := h.tiktokAccounts
	if client == nil {
		client = tiktok.NewAccountsClient()
	}
	tok, err := client.ExchangeCode(ctx, app.AppID, app.Secret, code, app.RedirectURL)
	if err != nil {
		h.failConnect(w, r, connectTikTokBusiness, tenantID, "token_exchange_failed", err.Error())
		return
	}
	if tok.Refresh == "" {
		h.failConnect(w, r, connectTikTokBusiness, tenantID, "no_refresh_token", "TikTok returned no refresh_token")
		return
	}
	// The name is only for the card; a failed read keeps the connection with a plain name.
	profile, perr := client.Profile(ctx, tok.Access, tok.OpenID)
	if perr != nil && h.logger != nil {
		h.logger.Warn("tiktok business profile read failed; connecting without a name")
	}
	acc := tiktokBusinessAccount(profile, tok, time.Now())
	if err := h.saveAccounts(ctx, tenantID, userID, []account{acc}); err != nil {
		h.failConnect(w, r, connectTikTokBusiness, tenantID, "persist_failed", err.Error())
		return
	}
	target := h.integrationsURL(ctx, tenantID, connectTikTokBusiness+"=connected&account="+url.QueryEscape(acc.DisplayName))
	http.Redirect(w, r, target, http.StatusFound)
}
