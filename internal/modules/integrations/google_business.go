package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Google Business Profile connection (owner 2026-12-20: MarketFlow owns it for every tenant;
// ordering held it before). The business signs in with the Google identity that manages its
// profile and grants business.manage; MarketFlow lists its locations, keeps the one it picks on
// the tenant's google_business_location ConnectedAccount row (tokens as ciphertext) and sets the
// tenant's review link in auth-api. It uses its own platform client (gbp.ProviderType), a client
// of the Cloud project Google approved for the Business Profile APIs, so its grant is separate
// from Calendar, YouTube, Google Ads and Search Console.

const providerGoogleBusiness = gbp.ProviderType

// ScopeBusinessManage reads and manages the person's Business Profiles.
const ScopeBusinessManage = "https://www.googleapis.com/auth/business.manage"

// GoogleBusinessDeps are the Business Profile connect's own parts.
type GoogleBusinessDeps struct {
	API        gbp.API           // Google's hosts; zero is Google's own
	ReviewLink gbp.SSOLink       // sets the review link in auth-api; zero skips it
	Push       *gbp.PushVerifier // checks review pushes; nil keeps the push route closed
}

// WithGoogleBusiness sets the Business Profile connect's parts.
func (h *Handler) WithGoogleBusiness(d GoogleBusinessDeps) *Handler {
	h.gbp = d
	return h
}

func (h *Handler) gbpAPI() gbp.API {
	a := h.gbp.API
	if a.HTTP == nil {
		a.HTTP = h.httpClient()
	}
	return a
}

// GoogleBusinessAuthorize returns the Google consent URL for connecting a Business Profile.
// @Summary Start the Google Business Profile connection for a tenant
// @Tags Integrations
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]string
// @Failure 503 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /integrations/google-business/authorize [get]
func (h *Handler) GoogleBusinessAuthorize(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := h.resolveTenantID(r)
	if tenantID == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "no tenant context; pass X-Tenant-ID or X-Tenant-Slug", nil)
		return
	}
	c, _, err := gbp.LoadPlatformClient(r.Context(), h.db, h.keys)
	if err != nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "oauth_not_configured", "platform Google Business Profile client not configured", nil)
		return
	}
	state, ok := h.issueStateOrFail(w, r, tenantID)
	if !ok {
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]string{"url": google.AuthCodeURL(c, []string{ScopeBusinessManage}, state)})
}

// pickedLocation is a location found at connect time with its account.
type pickedLocation struct {
	Account string
	Loc     gbp.PickLocation
}

// discover lists every account's locations (Google caps an identity's accounts in practice at a
// handful; each account answers up to 100 locations).
func (h *Handler) discover(ctx context.Context, token string) ([]gbp.GoogleAccount, []pickedLocation, error) {
	api := h.gbpAPI()
	accounts, err := api.Accounts(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	var out []pickedLocation
	for i, a := range accounts {
		if i == 10 {
			break
		}
		locs, err := api.Locations(ctx, token, a.Name)
		if err != nil {
			return accounts, nil, err
		}
		for _, l := range locs {
			out = append(out, pickedLocation{Account: a.Name, Loc: l})
		}
	}
	return accounts, out, nil
}

// GoogleBusinessCallback exchanges the code, finds the locations and stores the connection. One
// location is chosen at once; with several, the business picks one on the integrations page.
// @Summary Google Business Profile OAuth callback
// @Tags Integrations
// @Produce html
// @Param code query string true "Authorization code"
// @Param state query string true "Signed state"
// @Router /integrations/google-business/callback [get]
func (h *Handler) GoogleBusinessCallback(w http.ResponseWriter, r *http.Request) {
	const what = "google_business"
	ctx := r.Context()
	tenantID, userID, stErr := h.redeemState(w, r, r.URL.Query().Get("state"))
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
	c, _, err := gbp.LoadPlatformClient(ctx, h.db, h.keys)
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
	// The Business Profile client is its own grant, so a failed connect hands it back at once.
	if !google.HasScopes(tok.Scopes, []string{ScopeBusinessManage}) {
		h.revokeGrant(ctx, tenantID, tok.Refresh)
		h.failConnect(w, r, what, tenantID, "missing_scope", "granted: "+strings.Join(tok.Scopes, " "))
		return
	}
	accounts, locs, err := h.discover(ctx, tok.Access)
	if err != nil {
		h.revokeGrant(ctx, tenantID, tok.Refresh)
		reason := "account_read_failed"
		if _, off := gbp.DisabledAPI(err); off {
			reason = "gbp_api_disabled"
		} else if gbp.NotApproved(gbp.MapError(err)) {
			reason = "gbp_not_approved"
		}
		h.failConnect(w, r, what, tenantID, reason, err.Error())
		return
	}
	if len(accounts) == 0 || len(locs) == 0 {
		h.revokeGrant(ctx, tenantID, tok.Refresh)
		h.failConnect(w, r, what, tenantID, "no_account", "this Google identity manages no Business Profile location")
		return
	}
	tid, _ := uuid.Parse(tenantID)
	conn := gbpConnect{Account: locs[0].Account, Access: tok.Access, Refresh: tok.Refresh, Scopes: tok.Scopes,
		AccessExpires: time.Now().Add(tok.ExpiresIn), Via: "marketflow"}
	if len(locs) == 1 {
		conn.Pick = &locs[0]
	}
	row, err := h.saveGBPConnection(ctx, tid, userID, conn)
	if err != nil {
		h.failConnect(w, r, what, tenantID, "persist_failed", err.Error())
		return
	}
	q := "google_business=choose_location"
	if conn.Pick != nil {
		h.afterLocation(ctx, row, tok.Access)
		q = "google_business=connected&account=" + url.QueryEscape(conn.Pick.Loc.Title)
	}
	http.Redirect(w, r, h.integrationsURL(ctx, tenantID, q), http.StatusFound)
}

// gbpConnect is what a connect or an import stores.
type gbpConnect struct {
	Account       string
	Pick          *pickedLocation
	Access        string
	Refresh       string
	Scopes        []string
	AccessExpires time.Time
	Via           string
}

// saveGBPConnection keeps one connection row per tenant: the row already on the chosen location,
// else the tenant's newest row (the reference row of the ordering days keeps its id, so publishing
// jobs that point at it still work). Every other row of the tenant is revoked.
func (h *Handler) saveGBPConnection(ctx context.Context, tid uuid.UUID, authUserID string, c gbpConnect) (*ent.ConnectedAccount, error) {
	return SaveGBPConnection(ctx, h.db, h.keysEncrypt, tid, h.localUserID(ctx, tid, authUserID), c.toInput())
}

func (h *Handler) keysEncrypt(ctx context.Context, s string) (string, error) {
	return h.keys.Encrypt(ctx, s)
}

func (c gbpConnect) toInput() GBPConnectionInput {
	in := GBPConnectionInput{Account: c.Account, Access: c.Access, Refresh: c.Refresh, Scopes: c.Scopes,
		AccessExpires: c.AccessExpires, Via: c.Via}
	if c.Pick != nil {
		in.Location = gbp.JoinLocation(c.Pick.Account, c.Pick.Loc.Name)
		in.Account = c.Pick.Account
		in.LocationName = c.Pick.Loc.Title
		in.PlaceID = c.Pick.Loc.Metadata.PlaceID
		in.ReviewURL = gbp.ReviewURLFor(c.Pick.Loc.Metadata.PlaceID, c.Pick.Loc.Metadata.NewReviewURI)
	}
	return in
}

// GBPConnectionInput is one connection to store (a connect here or a copied ordering connection).
type GBPConnectionInput struct {
	Account       string // accounts/{id}
	Location      string // accounts/{a}/locations/{l}; "" while the business picks one
	LocationName  string
	PlaceID       string
	ReviewURL     string
	Access        string
	Refresh       string
	Scopes        []string
	AccessExpires time.Time
	Via           string
}

// SaveGBPConnection stores a connection on the tenant's one row, tokens sealed with encrypt. It is
// idempotent: the same input again rewrites the same row.
func SaveGBPConnection(ctx context.Context, db *ent.Client, encrypt func(context.Context, string) (string, error),
	tid uuid.UUID, connectedBy *uuid.UUID, in GBPConnectionInput) (*ent.ConnectedAccount, error) {
	if in.Refresh == "" {
		return nil, errors.New("a Business Profile connection needs a refresh token")
	}
	refresh, err := encrypt(ctx, in.Refresh)
	if err != nil {
		return nil, err
	}
	access := ""
	if in.Access != "" {
		if access, err = encrypt(ctx, in.Access); err != nil {
			return nil, err
		}
	}
	external := in.Location
	state := gbp.StateConnected
	if external == "" {
		external, state = in.Account, gbp.StateNeedsLocation
	}
	if external == "" {
		return nil, errors.New("a Business Profile connection needs an account or a location")
	}
	md := map[string]any{gbp.MetaState: state, gbp.MetaAccount: in.Account, gbp.MetaVia: in.Via,
		metaConnectedAt: time.Now().UTC().Format(time.RFC3339)}
	if !in.AccessExpires.IsZero() && access != "" {
		md[google.MetaAccessExpiresAt] = in.AccessExpires.UTC().Format(time.RFC3339)
	}
	if state == gbp.StateConnected {
		md[gbp.MetaPlaceID], md[gbp.MetaReviewURL] = in.PlaceID, in.ReviewURL
	}
	tx, err := db.Tx(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.PlatformEQ(gbp.Platform), connectedaccount.AccountTypeEQ(gbp.AccountType)).
		Order(ent.Desc(connectedaccount.FieldUpdatedAt)).All(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	var keep *ent.ConnectedAccount
	for _, r := range rows {
		if r.ExternalID == external {
			keep = r
		}
	}
	if keep == nil && len(rows) > 0 {
		keep = rows[0]
	}
	name := in.LocationName
	if name == "" {
		name = in.Account
	}
	var saved *ent.ConnectedAccount
	if keep != nil {
		upd := keep.Update().SetExternalID(external).SetDisplayName(truncate(name, 255)).SetStatus("active").
			SetRefreshCiphertext(refresh).SetMetadata(mergeMeta(keep.Metadata, md)).ClearExpiresAt()
		if access != "" {
			upd.SetTokenCiphertext(access)
		} else {
			upd.ClearTokenCiphertext()
		}
		if in.Scopes != nil {
			upd.SetScopes(in.Scopes)
		}
		if connectedBy != nil {
			upd.SetConnectedBy(*connectedBy)
		}
		saved, err = upd.Save(ctx)
	} else {
		cr := tx.ConnectedAccount.Create().SetTenantID(tid).SetPlatform(gbp.Platform).SetAccountType(gbp.AccountType).
			SetExternalID(external).SetDisplayName(truncate(name, 255)).SetStatus("active").
			SetRefreshCiphertext(refresh).SetMetadata(md).SetNillableConnectedBy(connectedBy)
		if access != "" {
			cr.SetTokenCiphertext(access)
		}
		if in.Scopes != nil {
			cr.SetScopes(in.Scopes)
		}
		saved, err = cr.Save(ctx)
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if _, err := tx.ConnectedAccount.Update().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(gbp.AccountType), connectedaccount.IDNEQ(saved.ID),
		connectedaccount.StatusNEQ("revoked")).
		SetStatus("revoked").ClearTokenCiphertext().ClearRefreshCiphertext().Save(ctx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return saved, tx.Commit()
}

func mergeMeta(old, add map[string]any) map[string]any {
	out := make(map[string]any, len(old)+len(add))
	for k, v := range old {
		out[k] = v
	}
	for k, v := range add {
		out[k] = v
	}
	return out
}

// afterLocation sets the review link in auth-api and switches on the review push for the
// location's Google account. Both are best effort: the connection is saved either way, and the
// next location pick tries again.
func (h *Handler) afterLocation(ctx context.Context, row *ent.ConnectedAccount, accessToken string) {
	if link, _ := row.Metadata[gbp.MetaReviewURL].(string); link != "" {
		if slug := h.tenantSlug(ctx, row.TenantID); slug != "" {
			if err := h.gbp.ReviewLink.Push(ctx, slug, link); err != nil {
				h.logger.Warn("review link not set in SSO", zap.String("tenant", slug), zap.Error(err))
			}
		}
	}
	_, extra, err := gbp.LoadPlatformClient(ctx, h.db, h.keys)
	topic := strings.TrimSpace(extra[gbp.KeyPubSubTopic])
	if err != nil || topic == "" {
		return
	}
	account := gbp.AccountOf(row.ExternalID)
	if account == "" || accessToken == "" {
		return
	}
	if err := h.gbpAPI().SubscribeReviews(ctx, accessToken, account, topic); err != nil {
		h.logger.Warn("google review push not switched on", zap.String("tenant", row.TenantID.String()), zap.Error(err))
		return
	}
	if _, err := row.Update().SetMetadata(mergeMeta(row.Metadata, map[string]any{gbp.MetaNotify: topic})).Save(ctx); err != nil {
		h.logger.Warn("review push not recorded", zap.Error(err))
	}
}

func (h *Handler) tenantSlug(ctx context.Context, tid uuid.UUID) string {
	t, err := h.db.Tenant.Query().Where(tenant.IDEQ(tid)).Select(tenant.FieldSlug).Only(ctx)
	if err != nil {
		return ""
	}
	return t.Slug
}

// gbpLocationView is one location the business may pick.
type gbpLocationView struct {
	Location string `json:"location"` // accounts/{a}/locations/{l}
	Title    string `json:"title"`
	Address  string `json:"address,omitempty"`
	PlaceID  string `json:"place_id,omitempty"`
	Current  bool   `json:"current"`
}

// gbpToken returns the tenant's row and a working access token, or answers the error.
func (h *Handler) gbpToken(w http.ResponseWriter, r *http.Request) (*ent.ConnectedAccount, string, bool) {
	tenantID, _ := h.resolveTenantID(r)
	tid, err := uuid.Parse(tenantID)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "no tenant context; pass X-Tenant-ID or X-Tenant-Slug", nil)
		return nil, "", false
	}
	row, err := gbp.Row(r.Context(), h.db, tid)
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "query_failed", err.Error(), nil)
		return nil, "", false
	}
	conn := gbp.FromRow(row)
	if conn == nil {
		httpapi.Error(w, http.StatusConflict, "not_connected", "connect your Google Business Profile first", nil)
		return nil, "", false
	}
	tok, err := gbp.NewStore(h.db, h.keys).AccessToken(r.Context(), conn)
	if err != nil {
		e := gbp.MapError(err)
		var ge *gbp.Error
		if errors.As(e, &ge) {
			httpapi.Error(w, ge.HTTPStatus, ge.Code, ge.Message, nil)
		} else {
			httpapi.Error(w, http.StatusBadGateway, "google_error", err.Error(), nil)
		}
		return nil, "", false
	}
	return row, tok, true
}

func addressOf(l gbp.PickLocation) string {
	if l.StorefrontAddress == nil {
		return ""
	}
	parts := append([]string{}, l.StorefrontAddress.AddressLines...)
	if l.StorefrontAddress.Locality != "" {
		parts = append(parts, l.StorefrontAddress.Locality)
	}
	return strings.Join(parts, ", ")
}

// GoogleBusinessLocations lists the locations the connected Google identity manages.
// @Summary List the Business Profile locations the business may pick
// @Tags Integrations
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /integrations/google-business/locations [get]
func (h *Handler) GoogleBusinessLocations(w http.ResponseWriter, r *http.Request) {
	row, tok, ok := h.gbpToken(w, r)
	if !ok {
		return
	}
	_, locs, err := h.discover(r.Context(), tok)
	if err != nil {
		h.googleFail(w, err)
		return
	}
	current := ""
	if s, _ := row.Metadata[gbp.MetaState].(string); s == gbp.StateConnected {
		current = row.ExternalID
	}
	out := make([]gbpLocationView, 0, len(locs))
	for _, l := range locs {
		full := gbp.JoinLocation(l.Account, l.Loc.Name)
		out = append(out, gbpLocationView{Location: full, Title: l.Loc.Title, Address: addressOf(l.Loc),
			PlaceID: l.Loc.Metadata.PlaceID, Current: full == current})
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"locations": out})
}

func (h *Handler) googleFail(w http.ResponseWriter, err error) {
	var ge *gbp.Error
	if errors.As(gbp.MapError(err), &ge) {
		httpapi.Error(w, ge.HTTPStatus, ge.Code, ge.Message, nil)
		return
	}
	httpapi.Error(w, http.StatusBadGateway, "google_error", err.Error(), nil)
}

// GoogleBusinessChooseLocation stores the location the business picked and sets its review link.
// @Summary Pick the Business Profile location MarketFlow works on
// @Tags Integrations
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body object true "{\"location\": \"accounts/1/locations/2\"}"
// @Success 200 {object} gbp.Status
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /integrations/google-business/location [put]
func (h *Handler) GoogleBusinessChooseLocation(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Location string `json:"location"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || strings.TrimSpace(in.Location) == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "location is required", nil)
		return
	}
	row, tok, ok := h.gbpToken(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	_, locs, err := h.discover(ctx, tok)
	if err != nil {
		h.googleFail(w, err)
		return
	}
	var pick *pickedLocation
	for i := range locs {
		if gbp.JoinLocation(locs[i].Account, locs[i].Loc.Name) == strings.Trim(in.Location, "/") {
			pick = &locs[i]
		}
	}
	if pick == nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "that location is not one this Google account manages", nil)
		return
	}
	c := gbpConnect{Account: pick.Account, Pick: pick, Access: tok, Via: viaOf(row)}
	refresh, err := h.keys.Decrypt(ctx, row.RefreshCiphertext)
	if err != nil || refresh == "" {
		httpapi.Error(w, http.StatusConflict, "reconnect", "connect your Google Business Profile again", nil)
		return
	}
	c.Refresh, c.Scopes = refresh, row.Scopes
	if exp, ok := row.Metadata[google.MetaAccessExpiresAt].(string); ok {
		c.AccessExpires, _ = time.Parse(time.RFC3339, exp)
	}
	saved, err := h.saveGBPConnection(ctx, row.TenantID, requestUserID(r), c)
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "persist_failed", err.Error(), nil)
		return
	}
	h.afterLocation(ctx, saved, tok)
	st, _ := gbp.New(h.db, h.keys).Status(ctx, row.TenantID.String())
	httpapi.JSON(w, http.StatusOK, st)
}

func viaOf(row *ent.ConnectedAccount) string {
	if v, _ := row.Metadata[gbp.MetaVia].(string); v != "" {
		return v
	}
	return "marketflow"
}

// revokeGoogleBusiness hands the Business Profile grant back on a disconnect. The client is its
// own grant, so no other Google integration depends on it. The review link stays in auth-api, so
// customers keep the button.
func (h *Handler) revokeGoogleBusiness(ctx context.Context, tenantID string) {
	tid, err := uuid.Parse(tenantID)
	if err != nil || h.keys == nil {
		return
	}
	row, err := gbp.Row(ctx, h.db, tid)
	if err != nil || row == nil || row.RefreshCiphertext == "" {
		return
	}
	if rt, err := h.keys.Decrypt(ctx, row.RefreshCiphertext); err == nil {
		h.revokeGrant(ctx, tenantID, rt)
	}
}
