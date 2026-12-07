package integrations

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
)

// "Set my Page website" (owner, 2026-11-30): one tap on the Integrations page sets the connected
// Facebook Page's website to the business's public link, so the "Link on our Page" line in every
// Facebook post leads somewhere. The link is marketingos.PublicLink: the business's own website,
// else its storefront, else for a Forever (FBO) tenant only its MarketFlow page /p/{slug} (owner,
// 2026-12-07: Codevertex was given its /p/ page). The connection already holds
// pages_manage_metadata. Only Facebook allows it; Instagram, TikTok and YouTube profile links are
// set by hand (business owner guide).

// PageWebsiteDeps are what the action needs: the approving roles' gate, the Graph client and the
// business's public link (marketingos.Service.PublicLink).
type PageWebsiteDeps struct {
	CanManage func(ctx context.Context, tenantID uuid.UUID) bool
	Graph     *meta.Client
	Link      func(ctx context.Context, tenantID uuid.UUID, portalBase string) (link, source string, err error)
}

// WithPageWebsite turns on POST /integrations/facebook-pages/{id}/website.
func (h *Handler) WithPageWebsite(d PageWebsiteDeps) *Handler {
	h.pageWebsite = d
	return h
}

// SetPageWebsite handles POST /api/v1/integrations/facebook-pages/{id}/website: the Page's
// website becomes the business's link page. Answers {"website": "..."}.
// @Summary Set the Facebook Page's website to the business's link page
// @Tags Integrations
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "The Facebook Page id (or the connected account id)"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /integrations/facebook-pages/{id}/website [post]
func (h *Handler) SetPageWebsite(w http.ResponseWriter, r *http.Request) {
	raw, _ := h.resolveTenantID(r)
	tid, err := uuid.Parse(raw)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return
	}
	d := h.pageWebsite
	if d.Graph == nil || d.CanManage == nil || !d.CanManage(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	// The Page's own id, the one the Integrations page lists (or MarketFlow's account id).
	ref := strings.TrimSpace(chi.URLParam(r, "id"))
	if ref == "" || len(ref) > 64 {
		httpapi.Error(w, http.StatusBadRequest, "invalid_account", "invalid Page id", nil)
		return
	}
	match := connectedaccount.ExternalIDEQ(ref)
	if id, err := uuid.Parse(ref); err == nil {
		match = connectedaccount.IDEQ(id)
	}
	ctx := r.Context()
	a, err := h.db.ConnectedAccount.Query().Where(match, connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(AccountFacebookPage), connectedaccount.StatusEQ("active")).Only(ctx)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "no connected Facebook Page with that id", nil)
		return
	}
	if d.Link == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "the business link cannot be read right now", nil)
		return
	}
	site, source, err := d.Link(ctx, tid, h.portalURL)
	switch {
	case errors.Is(err, marketingos.ErrNoPublicLink):
		httpapi.Error(w, http.StatusConflict, "no_website", "add your website or storefront to your business profile first", nil)
		return
	case err != nil:
		h.logger.Warn("page website: business link not read", zap.String("tenant_id", tid.String()), zap.Error(err))
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "the business link cannot be read right now; try again shortly", nil)
		return
	}
	tok, err := h.keys.Decrypt(ctx, a.TokenCiphertext)
	if err != nil || tok == "" {
		httpapi.Error(w, http.StatusConflict, "reconnect", "connect Facebook again in Settings, Integrations", nil)
		return
	}
	if err := d.Graph.SetPageWebsite(ctx, tok, a.ExternalID, site); err != nil {
		h.logger.Warn("page website not set", zap.String("page", a.ExternalID), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "meta_refused", "Facebook did not accept the change. Connect Facebook again if it keeps failing.", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"website": site, "source": source})
}
