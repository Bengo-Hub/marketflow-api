package seo

import (
	"context"
	"net/http"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Handler serves /api/v1/seo.
type Handler struct {
	DB     *ent.Client
	GBP    GBP // nil: the Business Profile shows as unavailable
	Logger *zap.Logger
	// HasFeature is subscriptions ConsumerHasFeature (the platform owner and demo pass).
	HasFeature func(ctx context.Context, tenantID, feature string) bool
	// CanManage gates the changes (link, replies, settings); nil allows every tenant user.
	CanManage func(ctx context.Context, tenantID uuid.UUID) bool
	// Drafter writes review replies (drafter.go); nil leaves drafts to a person.
	Drafter Drafter
}

// accountSearchConsoleSite is integrations.AccountSearchConsoleSite (one verified property).
const accountSearchConsoleSite = "search_console_site"

// SearchConsoleProperty is one connected property.
type SearchConsoleProperty struct {
	ID       string `json:"id"`
	Property string `json:"property"`
	Label    string `json:"label"`
	Status   string `json:"status"`
}

// Insights is GET /seo/insights.
type Insights struct {
	SearchConsole struct {
		Connected  bool                    `json:"connected"`
		Properties []SearchConsoleProperty `json:"properties"`
		// ConnectPath is the route that returns Google's consent link.
		ConnectPath string              `json:"connect_path"`
		Summary     *SearchTermsSummary `json:"summary"`
	} `json:"search_console"`
	BusinessProfile ProfileStatus   `json:"business_profile"`
	Features        map[string]bool `json:"features"`
}

// GetInsights godoc
// @Summary Search terms and the Business Profile status for the tenant
// @Description The last daily Search Console read (top terms with clicks, impressions, CTR,
// @Description position and page), the connected properties and the Business Profile status read
// @Description from the tenant's connection. waiting_google means Google has not granted API access yet.
// @Tags SEO
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} seo.Insights
// @Failure 403 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /seo/insights [get]
func (h *Handler) GetInsights(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var out Insights
	out.SearchConsole.ConnectPath = "/api/v1/integrations/search-console/authorize"
	out.SearchConsole.Properties = []SearchConsoleProperty{}
	accs, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(accountSearchConsoleSite), connectedaccount.StatusNEQ("revoked")).
		Order(ent.Asc(connectedaccount.FieldDisplayName)).All(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	for _, a := range accs {
		out.SearchConsole.Properties = append(out.SearchConsole.Properties,
			SearchConsoleProperty{ID: a.ID.String(), Property: a.ExternalID, Label: a.DisplayName, Status: a.Status})
	}
	out.SearchConsole.Connected = len(accs) > 0
	if out.SearchConsole.Summary, err = ReadTerms(ctx, h.DB, tid); err != nil {
		h.fail(w, err)
		return
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out.BusinessProfile, _ = readProfile(sctx, h.GBP, tid)
	if a, err := linkedProfile(ctx, h.DB, tid); err == nil && a != nil {
		out.BusinessProfile.Linked, out.BusinessProfile.AccountID = true, a.ID.String()
	}
	out.Features = map[string]bool{}
	for k, code := range map[string]string{"gbp_posts": FeatureGBPPosts, "review_autoreply": FeatureReviewAutoreply,
		"profile_autosync": FeatureProfileAutosync, "search_terms_ads": FeatureSearchTermsAds} {
		out.Features[k] = h.has(ctx, tid, code)
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// LinkProfile godoc
// @Summary The Business Profile connection, for pages that still ask to link it
// @Description Connecting the Business Profile in MarketFlow is the consent, so there is nothing
// @Description left to link: a connected location answers its status, anything else 409 with
// @Description what to do (connect_path starts the Google consent).
// @Tags SEO
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} seo.ProfileStatus
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /seo/business-profile/link [post]
func (h *Handler) LinkProfile(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ps, _ := readProfile(ctx, h.GBP, tid)
	if ps.State != ProfileConnected {
		httpapi.Error(w, http.StatusConflict, ps.State, ps.Message, nil)
		return
	}
	if a, err := linkedProfile(r.Context(), h.DB, tid); err == nil && a != nil {
		ps.AccountID = a.ID.String()
	}
	httpapi.JSON(w, http.StatusOK, ps)
}

// UnlinkProfile godoc
// @Summary Stop MarketFlow using the Business Profile
// @Description Drops the connection's tokens. DELETE /integrations/google_business does the same
// @Description and also hands the Google grant back. The review link stays.
// @Tags SEO
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 204
// @Security bearerAuth
// @Router /seo/business-profile/link [delete]
func (h *Handler) UnlinkProfile(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	if !ok {
		return
	}
	if _, err := h.DB.ConnectedAccount.Update().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(AccountBusinessProfile)).SetStatus("revoked").
		ClearTokenCiphertext().ClearRefreshCiphertext().Save(r.Context()); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) has(ctx context.Context, tid uuid.UUID, code string) bool {
	return h.HasFeature == nil || h.HasFeature(ctx, tid.String(), code)
}

// manager is the tenant of a change request, after the role check.
func (h *Handler) manager(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return tid, false
	}
	if h.CanManage != nil && !h.CanManage(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return tid, false
	}
	return tid, true
}

func tenantOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return uuid.Nil, false
	}
	return id, true
}

func userOf(r *http.Request) *uuid.UUID {
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil {
		if id, err := uuid.Parse(c.Subject); err == nil {
			return &id
		}
	}
	return nil
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	if ent.IsNotFound(err) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "not found", nil)
		return
	}
	if h.Logger != nil {
		h.Logger.Error("seo request failed", zap.Error(err))
	}
	httpapi.Error(w, http.StatusInternalServerError, "internal_error", "something went wrong", nil)
}
