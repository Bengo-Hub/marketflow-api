package integrations

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// "Set my Page website" (owner, 2026-11-30): one tap on the Integrations page sets the connected
// Facebook Page's website to the business's MarketFlow link page (/p/{slug}), so the "Link on
// our Page" line in every Facebook post leads somewhere. The connection already holds
// pages_manage_metadata. Only Facebook allows it; Instagram, TikTok and YouTube profile links are
// set by hand (business owner guide).

// PageWebsiteDeps are what the action needs: the approving roles' gate and the Graph client.
type PageWebsiteDeps struct {
	CanManage func(ctx context.Context, tenantID uuid.UUID) bool
	Graph     *meta.Client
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
	t, err := h.db.Tenant.Get(ctx, tid)
	base := strings.TrimRight(h.portalURL, "/")
	if err != nil || base == "" || t.Slug == "" {
		httpapi.Error(w, http.StatusConflict, "no_link_page", "the business has no link page yet", nil)
		return
	}
	site := base + "/p/" + url.PathEscape(t.Slug)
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
	httpapi.JSON(w, http.StatusOK, map[string]any{"website": site})
}
