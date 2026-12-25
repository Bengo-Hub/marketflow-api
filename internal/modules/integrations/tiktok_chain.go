package integrations

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
)

// TikTok in one go (owner, 2026-12-25: linking the TikTok connections should be as easy as
// Google's). TikTok gives each product its own app and consent page, so one grant cannot cover
// them the way one Google grant covers Calendar, YouTube and Ads. Instead one button runs them one
// after another: TikTok for Business (ads), then posting, then comments. A step the business has
// already connected, or the platform has not set up (comments before TikTok grants the Accounts
// product), is skipped. Each callback carries the steps left in its single use state and, on
// success, sends the browser straight to the next consent page; a failed or cancelled step ends
// the run with that step's message, and the cards keep their own Connect buttons.

// Steps of the TikTok chain, named by the provider type each one connects.
const (
	stepTikTokAds      = "tiktok_ads"
	stepTikTokPosting  = providerTikTok         // "tiktok"
	stepTikTokComments = providerTikTokBusiness // "tiktok_accounts"
)

// tiktokChain is the order: ads first (it needs the TikTok for Business login), then the two that
// use the TikTok app account.
var tiktokChain = []string{stepTikTokAds, stepTikTokPosting, stepTikTokComments}

// tiktokStepTypes are the connected account types that mean a step is done.
var tiktokStepTypes = map[string]string{
	stepTikTokAds:      AccountTikTokAdvertiser,
	stepTikTokPosting:  AccountTikTokCreator,
	stepTikTokComments: AccountTikTokBusiness,
}

// TikTokConnectAll starts the first TikTok connection the business still needs.
// @Summary Connect every TikTok product in one run (ads, posting, comments)
// @Description Returns the consent URL of the first TikTok connection the business lacks; each
// @Description callback then opens the next one. url is empty when nothing is left to connect.
// @Tags Integrations
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]string
// @Failure 503 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /integrations/tiktok-all/authorize [get]
func (h *Handler) TikTokConnectAll(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := h.resolveTenantID(r)
	if tenantID == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant",
			"no tenant context; pass X-Tenant-ID or X-Tenant-Slug", nil)
		return
	}
	u, full, err := h.nextTikTok(w, r, tenantID, requestUserID(r), tiktokChain)
	if err != nil {
		if h.logger != nil {
			h.logger.Warn("tiktok connect all: not started")
		}
		writeStateUnavailable(w)
		return
	}
	if u == "" && full {
		httpapi.Error(w, http.StatusPaymentRequired, "usage_limit_exceeded",
			"Your plan has no room for another connection. Remove one or upgrade for more.", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]string{"url": u})
}

// nextTikTok is the consent URL of the first step in chain the business has not connected, the
// platform has set up and the plan has room for, with a state that carries the steps after it.
// The URL is "" when none is left; full then says a step was left out only for the plan.
func (h *Handler) nextTikTok(w http.ResponseWriter, r *http.Request, tenantID, userID string, chain []string) (string, bool, error) {
	ctx := r.Context()
	full := false
	for i, step := range chain {
		if h.tiktokStepDone(ctx, tenantID, step) {
			continue
		}
		build, err := h.tiktokStepURL(ctx, step)
		if err != nil {
			continue // not set up on the platform: the step waits for its card
		}
		if !h.hasStepRoom(ctx, tenantID, step) {
			full = true
			continue
		}
		state, err := h.issueStateFor(w, r, tenantID, userID, chain[i+1:])
		if err != nil {
			return "", full, err
		}
		u, err := build(state)
		return u, full, err
	}
	return "", full, nil
}

// hasStepRoom applies the plan's connection limit to a chained step (the provider types are the
// plan's own: tiktok_ads, tiktok, tiktok_accounts).
func (h *Handler) hasStepRoom(ctx context.Context, tenantID, step string) bool {
	tid, err := uuid.Parse(tenantID)
	if h.stepRoom == nil || err != nil {
		return true
	}
	return h.stepRoom(ctx, tid, step)
}

// continueTikTok sends a successful TikTok callback on to the next step of its chain, or back to
// the integrations page with done when the chain is over.
func (h *Handler) continueTikTok(w http.ResponseWriter, r *http.Request, tenantID, userID string, chain []string, done string) {
	if len(chain) > 0 {
		next, _, err := h.nextTikTok(w, r, tenantID, userID, chain)
		if err == nil && next != "" {
			http.Redirect(w, r, next, http.StatusFound)
			return
		}
	}
	http.Redirect(w, r, h.integrationsURL(r.Context(), tenantID, done), http.StatusFound)
}

// tiktokStepDone reports whether the business has an active connection for the step.
func (h *Handler) tiktokStepDone(ctx context.Context, tenantID, step string) bool {
	tid, err := uuid.Parse(tenantID)
	if err != nil {
		return false
	}
	n, err := h.db.ConnectedAccount.Query().
		Where(connectedaccount.TenantID(tid), connectedaccount.AccountTypeEQ(tiktokStepTypes[step]),
			connectedaccount.StatusEQ("active")).
		Count(ctx)
	return err == nil && n > 0
}

// errStepNotSetUp means the platform has not saved the step's app yet.
var errStepNotSetUp = errors.New("tiktok step not set up on the platform")

// tiktokStepURL returns how to build a step's consent URL from a state, or errStepNotSetUp. The
// single authorize handlers use the same builders.
func (h *Handler) tiktokStepURL(ctx context.Context, step string) (func(state string) (string, error), error) {
	switch step {
	case stepTikTokAds:
		creds, err := h.tiktokPlatform(ctx)
		if err != nil || creds["app_id"] == "" {
			return nil, errStepNotSetUp
		}
		return func(state string) (string, error) { return tiktokAdsAuthURL(creds, state), nil }, nil
	case stepTikTokPosting:
		if h.keys == nil {
			return nil, errStepNotSetUp
		}
		app, err := tiktok.LoadApp(ctx, h.db, h.keys)
		if err != nil {
			return nil, errStepNotSetUp
		}
		return func(state string) (string, error) { return tiktok.AuthCodeURL(app, tiktok.ConnectScopes, state), nil }, nil
	case stepTikTokComments:
		if h.keys == nil {
			return nil, errStepNotSetUp
		}
		app, err := tiktok.LoadBusinessApp(ctx, h.db, h.keys)
		if err != nil {
			return nil, errStepNotSetUp
		}
		return func(state string) (string, error) { return tiktok.BusinessAuthCodeURL(app, state) }, nil
	}
	return nil, fmt.Errorf("unknown tiktok step %q", step)
}

// tiktokAdsAuthURL is TikTok's advertiser authorization page for the ads app.
func tiktokAdsAuthURL(creds map[string]string, state string) string {
	return fmt.Sprintf("%s?app_id=%s&redirect_uri=%s&state=%s", tiktokAuthURL,
		url.QueryEscape(creds["app_id"]), url.QueryEscape(creds["redirect_url"]), url.QueryEscape(state))
}
