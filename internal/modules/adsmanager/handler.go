package adsmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/custom_agents"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Handler serves /api/v1/ads.
type Handler struct {
	DB   *ent.Client
	Keys *encryption.KeyProvider
	Meta *meta.Client
	// BusinessCity is the head office city (marketingos.HeadOfficeCity) for the boost review; nil skips the local tip.
	BusinessCity func(ctx context.Context, tenantID uuid.UUID) string
	// BusinessAddress is the head office address (marketingos.HeadOfficeAddress), the default ad description.
	BusinessAddress func(ctx context.Context, tenantID uuid.UUID) string
	// HasFeature reports a plan feature (paid_ads_launch means no launch charge).
	HasFeature func(ctx context.Context, tenantID, feature string) bool
	// PlanFeature reports a plan feature with the platform owner's bypass (subscriptions
	// ConsumerHasFeature), for features that grant no money: dynamic creative. nil allows it.
	PlanFeature func(ctx context.Context, tenantID, feature string) bool
	// Charge spends launch credits through marketflow-ai; nil means unmetered (development).
	Charge func(ctx context.Context, tenantID uuid.UUID, units int64, key, desc string) (bool, error)
	// CanLaunch gates launches (the approving roles); nil allows every member.
	CanLaunch     func(ctx context.Context, tenantID uuid.UUID) bool
	LaunchCredits int
	// Enabled is the platform switch ProviderSetting ads/meta_enabled (Meta App Review).
	Enabled func(ctx context.Context) bool
	// Codes confirms large boosts with a WhatsApp code (boost_otp.go); nil turns the check off.
	Codes *BoostCodes
	// KESPer is how many KES one unit of a currency is worth (fxrate.Rates.KESPer, treasury's
	// platform rate), to size a non-KES boost against the code threshold. nil, or an error, means
	// a non-KES boost always needs the code.
	KESPer func(ctx context.Context, currency string) (float64, error)
	// WABoost is the platform's default boost for a WhatsApp Boost it tap (whatsapp_boost.go);
	// a tenant's own whatsapp_boost metadata overrides it.
	WABoost WABoostDefaults
	// RunAds is the unified Run ads plan (runads.go); nil switches it off.
	RunAds *RunAdsDeps
	// AdLink is an ad's lead page link for paid ads (creative.PostKit.AdLink, which makes the page
	// when there is none); PrivacyURL is the business's own privacy policy link. nil for none.
	AdLink     func(ctx context.Context, v *ent.CreativeVersion, source string) string
	PrivacyURL func(t *ent.Tenant) string
	// AdText is a Meta ad's primary text (creative.PostKit.AdText: the ad's caption, else written once
	// by the free writer); nil uses the ad's own words.
	AdText func(ctx context.Context, v *ent.CreativeVersion) string
	// BookingLink is the business's booking page tagged for a paid ad ("" when off; Google adds it
	// as a "Book a call" sitelink, ads.booking_sitelink). nil for none.
	BookingLink func(ctx context.Context, v *ent.CreativeVersion, source string) string
	// Gate reads the plan's ad optimisations (adtier): each platform's creative automation, search
	// themes, Google's brand guidelines. nil allows all.
	Gate *adtier.Gate
	// Writer is marketflow-ai's field writer: it writes the headline of a boost that has none
	// (headline.go). nil leaves the brief's title as the fallback.
	Writer *fieldsuggest.Client
	// Interests finds the interests a Meta ad's audience starts from; nil shows none.
	Interests *adinterests.Finder
	// Compliance reads the words a person typed for a boost before it is paid; nil checks nothing.
	// Run ads needs no check of its own: it runs an approved ad's words.
	Compliance *compliance.Gate
	// AdFacts is what an ad sells and the facts its words may rely on (creative.Service.AdFacts), for
	// Compliance; nil gives none.
	AdFacts func(ctx context.Context, tenantID, versionID uuid.UUID) (offering, facts string)
	Logger  *zap.Logger
}

// DefaultLaunchCredits is the fixed charge for a client without a plan (platform config).
const DefaultLaunchCredits = 10

// AccountView is one ad account with its health.
type AccountView struct {
	ConnectedID string `json:"connected_account_id"`
	ID          string `json:"ad_account_id"`
	Name        string `json:"name"`
	Currency    string `json:"currency"`
	Country     string `json:"country,omitempty"`
	Active      bool   `json:"active"`
	Problem     string `json:"problem,omitempty"`
	// Reconnect: only connecting Meta again clears Problem (the login ended).
	Reconnect bool `json:"reconnect,omitempty"`
	// LockedAt is when Facebook last refused every change until its owner confirms who they are
	// (metalock). It is a warning: only the next change shows whether they have.
	LockedAt *time.Time `json:"locked_at,omitempty"`
	// Hold is what the owner does about LockedAt, so the Boost window says it before a new ad is
	// refused as well.
	Hold    *Remedy `json:"hold,omitempty"`
	Funding Funding `json:"funding,omitempty"`
	// Owner is portfolio, personal or unknown.
	Owner string `json:"owner,omitempty"`
}

// Accounts handles GET /api/v1/ads/accounts: the tenant's connected Meta ad accounts with live
// health (at most 10 checked), the one ads run on first; hidden accounts are left out.
// @Summary Connected ad accounts with health
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/accounts [get]
func (h *Handler) Accounts(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	rows, err := h.adUsable(r.Context(), tid, adaccounts.Meta, h.waBoostDefaults(r.Context(), tid).AdAccountConnID)
	if err != nil {
		h.fail(w, err)
		return
	}
	if len(rows) > 10 {
		rows = rows[:10]
	}
	out := make([]AccountView, 0, len(rows))
	for _, a := range rows {
		v := AccountView{ConnectedID: a.ID.String(), ID: a.ExternalID, Name: a.DisplayName, Owner: adaccounts.Owner(a)}
		if at, locked := metalock.Since(a, time.Now()); locked {
			v.LockedAt, v.Hold = &at, OwnerRemedy(a.ExternalID, false)
		}
		tok, err := h.token(r.Context(), a)
		if err != nil {
			v.Problem, v.Reconnect = "reconnect this ad account", true
			out = append(out, v)
			continue
		}
		health, err := h.Meta.AdAccountHealth(r.Context(), tok, a.ExternalID)
		if err != nil {
			// A login Meta ended never answers again, so "try again" would send people in circles.
			v.Problem = "Meta did not answer; try again"
			if meta.LoginEnded(err) {
				v.Problem, v.Reconnect = meta.LoginEndedText, true
			}
			out = append(out, v)
			continue
		}
		q := BuildQuote(health, 1, 1, 0)
		v.Currency, v.Country, v.Active, v.Funding = health.Currency, health.Country, health.AccountStatus == meta.AccountActive, q.Funding
		if !v.Active {
			v.Problem = accountProblem(health)
		}
		out = append(out, v)
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// CreateKESAccount handles POST /api/v1/ads/accounts/kes {business_id?, name?}: a KES ad account
// (Nairobi time) in the client's own business portfolio, for M-Pesa on Meta. It uses the user
// token of an ad account the client already connected (a USD one, say); a client with no ad
// account connects Meta again after creating one in Meta Business Suite.
// @Summary Create a KES ad account in the client's business portfolio
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 201 {object} AccountView
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads/accounts/kes [post]
func (h *Handler) CreateKESAccount(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if h.CanLaunch != nil && !h.CanLaunch(ctx, tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can create an ad account", nil)
		return
	}
	var in struct {
		BusinessID string `json:"business_id"`
		Name       string `json:"name"`
		PageConnID string `json:"page_connected_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	src, err := h.DB.ConnectedAccount.Query().
		Where(connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ("meta_ad_account"), connectedaccount.StatusEQ("active")).
		First(ctx)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "no_meta_user", "create an ad account in Meta Business Suite first, then connect Meta again", nil)
		return
	}
	tok, err := h.token(ctx, src)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect Meta to continue", nil)
		return
	}
	businessID := in.BusinessID
	if businessID == "" {
		bs, err := h.Meta.Businesses(ctx, tok)
		if err != nil || len(bs) == 0 {
			httpapi.Error(w, http.StatusConflict, "no_business", "Meta shows no business portfolio for this login; create one in Meta Business Suite", nil)
			return
		}
		if len(bs) > 1 {
			httpapi.JSON(w, http.StatusConflict, map[string]any{"error": "choose the business portfolio for the new ad account", "code": "choose_business", "businesses": bs})
			return
		}
		businessID = bs[0].ID
	}
	pageID := ""
	if in.PageConnID != "" {
		if p, err := h.account(ctx, tid, in.PageConnID, "facebook_page"); err == nil {
			pageID = p.ExternalID
		}
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "MarketFlow KES"
	}
	actID, err := h.Meta.CreateKESAdAccount(ctx, tok, businessID, name, pageID)
	if err != nil {
		httpapi.Error(w, http.StatusBadGateway, "meta_refused", "Meta did not create the ad account: "+err.Error(), nil)
		return
	}
	row, err := h.DB.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID(actID).SetDisplayName(name).SetTokenCiphertext(src.TokenCiphertext).SetScopes(src.Scopes).
		SetMetadata(map[string]any{"currency": "KES", "business_id": businessID, "created_by_marketflow": true}).Save(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, AccountView{ConnectedID: row.ID.String(), ID: actID, Name: name, Currency: "KES", Active: true})
}

// QuoteInput is the body of POST /ads/quote.
type QuoteInput struct {
	AdAccountConnID string `json:"ad_account_connected_id"`
	// Budget is the total for the days, or with budget_mode "daily" the amount for each day.
	Budget int64 `json:"budget"`
	Days   int   `json:"days"`
	// BudgetMode is "total" (the default: one lifetime budget for the dates) or "daily" (Budget
	// every day, owner 2026-12-08).
	BudgetMode string `json:"budget_mode,omitempty"`
	// NoEndDate runs a daily boost until it is paused; Days is then the days it is quoted for.
	NoEndDate bool `json:"no_end_date,omitempty"`
}

// mode is the budget mode asked for: BudgetDaily, else BudgetTotal.
func (in QuoteInput) mode() string {
	if strings.EqualFold(strings.TrimSpace(in.BudgetMode), BudgetDaily) {
		return BudgetDaily
	}
	return BudgetTotal
}

// total is the boost's budget over its quoted days, in whole units.
func (in QuoteInput) total() int64 {
	if in.mode() == BudgetDaily && in.Days > 0 {
		return in.Budget * int64(in.Days)
	}
	return in.Budget
}

// Quote handles POST /api/v1/ads/quote (gate G7): the ad budget the client pays Meta, any
// shortfall, and MarketFlow's launch credits.
// @Summary Quote a boost
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} Quote
// @Security bearerAuth
// @Router /ads/quote [post]
func (h *Handler) Quote(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in QuoteInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	q, _, _, err := h.boostQuote(r.Context(), tid, in)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_account", err.Error(), nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, q)
}

func (h *Handler) quote(ctx context.Context, tid uuid.UUID, in QuoteInput) (Quote, *ent.ConnectedAccount, string, error) {
	acc, err := h.account(ctx, tid, in.AdAccountConnID, "meta_ad_account")
	if err != nil {
		return Quote{}, nil, "", fmt.Errorf("choose a connected ad account")
	}
	if h.adPrefs(ctx, tid).Hidden(adaccounts.Meta, acc.ExternalID) {
		return Quote{}, nil, "", fmt.Errorf("this ad account is hidden; show it again in Settings, Ads setup, or choose another")
	}
	tok, err := h.token(ctx, acc)
	if err != nil {
		return Quote{}, nil, "", fmt.Errorf("reconnect this ad account")
	}
	health, err := h.Meta.AdAccountHealth(ctx, tok, acc.ExternalID)
	if meta.LoginEnded(err) {
		return Quote{}, nil, "", errors.New(meta.LoginEndedText)
	}
	if err != nil {
		return Quote{}, nil, "", fmt.Errorf("Meta did not answer about this ad account; try again")
	}
	credits := h.LaunchCredits
	if h.HasFeature != nil && h.HasFeature(ctx, tid.String(), "paid_ads_launch") {
		credits = 0
	}
	q := BuildQuote(health, in.total(), in.Days, credits)
	if q.Shortfall > 0 {
		q.TaxPercent = PrepaidTax(ctx, h.DB, health)
	}
	q.BudgetMode = in.mode()
	if q.BudgetMode == BudgetDaily {
		q.DailyBudget, q.NoEndDate = in.Budget, in.NoEndDate
		if in.Days > 0 {
			q.MinDaily = ceilDiv(q.MinBudget, int64(in.Days))
		}
	}
	q.DynamicCreative = h.dynamicAvailable(ctx, tid) == ""
	return q, acc, tok, nil
}

func ceilDiv(a, b int64) int64 {
	if b <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

// dynamicAvailable says why this business cannot run a dynamic creative boost, "" when it can:
// the plan feature (the platform owner passes), the switch and a Meta pixel.
func (h *Handler) dynamicAvailable(ctx context.Context, tid uuid.UUID) string {
	switch {
	case h.PlanFeature != nil && !h.PlanFeature(ctx, tid.String(), FeatureDynamicCreative):
		return "testing hooks and videos in one ad is on the Growth plan and up"
	case !DynamicSwitchOn(ctx, h.DB, tid):
		return "testing hooks and videos in one ad is not switched on yet"
	case TenantPixel(ctx, h.DB, tid) == "":
		return "testing hooks and videos needs your Meta pixel; set it up in Settings, Ads setup"
	}
	return ""
}

// BoostInput is the body of POST /ads/boosts: the confirmed quote plus the creative.
type BoostInput struct {
	QuoteInput
	PageConnID string `json:"page_connected_id"`
	AssetID    string `json:"asset_id"`
	// ExtraAssetIDs are up to two more approved videos run as more ads in the same ad set (away
	// decision 23): the budget is shared, so the optimiser can pause the weaker ones.
	ExtraAssetIDs []string `json:"extra_asset_ids,omitempty"`
	Objective     string   `json:"objective"` // the goal: leads | sales | whatsapp | traffic (goal.go)
	Countries     []string `json:"countries"`
	// Cities, when set, target people near these cities instead of whole countries (keys from
	// GET /ads/geo/cities).
	Cities   []meta.GeoCity `json:"cities,omitempty"`
	AgeMin   int            `json:"age_min"`
	AgeMax   int            `json:"age_max"`
	Message  string         `json:"message"`
	Headline string         `json:"headline"`
	// Description is the line under the headline; empty uses the head office address (BusinessAddress).
	Description    string `json:"description,omitempty"`
	Link           string `json:"link"`
	WhatsAppNumber string `json:"whatsapp_number"`
	Welcome        string `json:"welcome"`
	// PrivacyURL is the business's privacy policy, required by Meta on a leads instant form.
	PrivacyURL string    `json:"privacy_url"`
	StartAt    time.Time `json:"start_at"`
	// ConfirmNoEnd is the owner's yes to a daily boost with no end date: it spends every day until
	// paused, so without it the boost is answered 409 confirm_no_end.
	ConfirmNoEnd bool `json:"confirm_no_end,omitempty"`
	// OTPID and OTPCode confirm a boost at or above the tenant's threshold (POST /ads/boosts/otp).
	OTPID   string `json:"otp_id,omitempty"`
	OTPCode string `json:"otp_code,omitempty"`
	// Dynamic runs a website boost as one Meta dynamic creative ad that mixes the video's hooks
	// and the extra videos ("Test my hooks and videos"). Plan feature marketflow_dynamic_creative.
	Dynamic bool `json:"dynamic,omitempty"`
	// Interests are where the ad's Advantage+ audience starts (GET /ads/boost-audience). Left out
	// (null), the launch finds them; an empty list means none.
	Interests []meta.Interest `json:"interests"`
	// OverrideReason is why the words are right as they are, after a compliance_review answer that
	// says may_override.
	OverrideReason string `json:"override_reason,omitempty"`
}

// Boost handles POST /api/v1/ads/boosts: checks everything, charges the launch credits once,
// and queues the launch; the worker creates the PAUSED Meta objects and goes live after review
// and funding. A total at or above the tenant's boost_otp_threshold_kes needs otp_id and otp_code
// from POST /ads/boosts/otp, or it is answered 428 otp_required with threshold_kes.
// @Summary Boost an approved video
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body BoostInput true "The boost"
// @Success 201 {object} map[string]interface{}
// @Failure 402 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 422 {object} httpapi.ErrorResponse
// @Failure 428 {object} map[string]interface{}
// @Failure 503 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads/boosts [post]
func (h *Handler) Boost(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if h.Enabled != nil && !h.Enabled(ctx) {
		httpapi.Error(w, http.StatusConflict, "ads_disabled", "paid ads are not switched on yet", nil)
		return
	}
	if h.CanLaunch != nil && !h.CanLaunch(ctx, tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can launch ads", nil)
		return
	}
	var in BoostInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	objective, okObj := objectives[in.Objective]
	switch {
	case !okObj:
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", errGoal, nil)
		return
	case strings.TrimSpace(in.Message) == "" || utf8.RuneCountInString(in.Message) > 2000:
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "the ad text is required (at most 2,000 characters)", nil)
		return
	case objective == outcomeLeads && !strings.HasPrefix(strings.TrimSpace(in.PrivacyURL), "https://"):
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "a leads ad needs your privacy policy link (https), which Meta shows on the form", nil)
		return
	case objective == outcomeTraffic && !strings.HasPrefix(in.Link, "https://"):
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "a link ad needs an https link", nil)
		return
	}
	if in.Dynamic {
		// Meta's docs allow a dynamic creative traffic ad set only with OFFSITE_CONVERSIONS (a
		// pixel event), and an instant form or WhatsApp ad is not in the documented asset feed.
		switch {
		case objective != outcomeTraffic:
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "testing hooks and videos in one ad runs on website ads only", nil)
			return
		case utf8.RuneCountInString(strings.TrimSpace(in.Message)) > meta.MaxFeedBodyRunes:
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("to test hooks the ad text must be at most %d characters", meta.MaxFeedBodyRunes), nil)
			return
		}
		if why := h.dynamicAvailable(ctx, tid); why != "" {
			httpapi.Error(w, http.StatusConflict, "dynamic_unavailable", why, nil)
			return
		}
	}
	if len(in.Countries) == 0 {
		in.Countries = []string{"KE"}
	}
	if len(in.Cities) > 10 {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "choose at most 10 places", nil)
		return
	}
	for i, c := range in.Cities {
		if strings.TrimSpace(c.Key) == "" {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "each place needs its Meta key (from the place search)", nil)
			return
		}
		in.Cities[i].RadiusKm = h.localRadius(ctx, c.RadiusKm)
	}
	if len(in.Interests) > meta.MaxInterests {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("choose at most %d interests", meta.MaxInterests), nil)
		return
	}
	for _, x := range in.Interests {
		if strings.TrimSpace(x.ID) == "" {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "each interest needs its Meta id", nil)
			return
		}
	}
	q, acc, _, err := h.boostQuote(ctx, tid, in.QuoteInput)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_account", err.Error(), nil)
		return
	}
	if q.MinBudget > 0 && q.Budget > 0 && q.Budget < q.MinBudget {
		// Under the platform's lowest budget for these days (adbudget): refused, with the fix.
		httpapi.Error(w, http.StatusBadRequest, "budget_too_low", strings.Join(q.Blockers, "; "),
			map[string]any{"quote": q, "min_budget": q.MinBudget, "recommended_budget": q.RecommendedBudget})
		return
	}
	if len(q.Blockers) > 0 {
		httpapi.Error(w, http.StatusConflict, "not_ready", strings.Join(q.Blockers, "; "), map[string]any{"quote": q})
		return
	}
	if q.BudgetMode == BudgetDaily && q.NoEndDate && !in.ConfirmNoEnd {
		// No end date means no ceiling on Meta's side: the owner says yes to it first.
		httpapi.JSON(w, http.StatusConflict, map[string]any{"error": "confirm_no_end", "code": "confirm_no_end", "quote": q,
			"message": fmt.Sprintf("This boost spends %s a day until you pause it, about %s in %d days. Confirm to go ahead, or choose an end date.",
				money(q.DailyBudget, q.Currency), money(q.DailyBudget*NoEndSpendDays, q.Currency), NoEndSpendDays)})
		return
	}
	page, err := h.account(ctx, tid, in.PageConnID, "facebook_page")
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_page", "choose the Facebook Page the ad runs as", nil)
		return
	}
	if objective == outcomeLeads {
		if terms := h.leadTerms(ctx, page); terms != nil && !*terms {
			leadTermsRequired(w)
			return
		}
	}
	assetID, err := uuid.Parse(in.AssetID)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "asset_id is required", nil)
		return
	}
	asset, err := h.DB.CreativeAsset.Query().
		Where(creativeasset.IDEQ(assetID), creativeasset.TenantIDEQ(tid), creativeasset.KindEQ("video"), creativeasset.PurgedAtIsNil()).Only(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	if ok, _ := h.DB.CreativeVersion.Query().Where(creativeversion.IDEQ(asset.VersionID), creativeversion.StatusEQ("approved")).Exist(ctx); !ok {
		httpapi.Error(w, http.StatusConflict, "not_approved", "approve the video before boosting it", nil)
		return
	}
	if err := brandimages.CheckUse(ctx, h.DB, tid, asset.VersionID); err != nil {
		h.useRefused(w, err)
		return
	}
	if !h.withinAgentCeiling(w, r, tid, asset.VersionID, q.spendCap(), q.Currency) {
		return
	}
	if len(in.ExtraAssetIDs) > maxExtraCreatives {
		httpapi.Error(w, http.StatusBadRequest, "too_many_creatives", "a boost runs at most three videos", nil)
		return
	}
	extras := make([]string, 0, len(in.ExtraAssetIDs))
	for _, raw := range in.ExtraAssetIDs {
		xid, err := uuid.Parse(raw)
		if err != nil || xid == asset.ID {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "each extra video must be a different approved video", nil)
			return
		}
		x, err := h.DB.CreativeAsset.Query().
			Where(creativeasset.IDEQ(xid), creativeasset.TenantIDEQ(tid), creativeasset.KindEQ("video"), creativeasset.PurgedAtIsNil()).Only(ctx)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "an extra video was not found", nil)
			return
		}
		if ok, _ := h.DB.CreativeVersion.Query().Where(creativeversion.IDEQ(x.VersionID), creativeversion.StatusEQ("approved")).Exist(ctx); !ok {
			httpapi.Error(w, http.StatusConflict, "not_approved", "approve every video before boosting it", nil)
			return
		}
		if err := brandimages.CheckUse(ctx, h.DB, tid, x.VersionID); err != nil {
			h.useRefused(w, err)
			return
		}
		extras = append(extras, x.ID.String())
	}
	words := compliance.Check{TenantID: tid, Subject: "boost", SubjectID: &asset.VersionID, Reason: in.OverrideReason,
		Lines: []compliance.Line{{Key: "ad text", Text: in.Message}, {Key: "headline", Text: in.Headline},
			{Key: "description", Text: in.Description}, {Key: "WhatsApp welcome", Text: in.Welcome}}}
	if h.AdFacts != nil && h.Compliance != nil {
		words.Offering, words.Facts = h.AdFacts(ctx, tid, asset.VersionID)
	}
	if !h.Compliance.Allow(w, r, words) {
		return
	}
	// Last check before money moves, so a code is only used up by a boost that goes ahead.
	if !h.boostConfirmed(w, r, tid, in, asset.ID.String(), q) {
		return
	}

	start := in.StartAt.UTC()
	if start.Before(time.Now().UTC()) {
		start = time.Now().UTC().Add(10 * time.Minute)
	}
	end := start.AddDate(0, 0, q.Days)
	if q.BudgetMode == BudgetDaily && q.NoEndDate {
		end = time.Time{} // runs until paused (confirmed above)
	}
	// The campaign is named after the headline the owner typed; one written for them below goes on
	// the ad, while the name keeps the brief and the date.
	name := strings.TrimSpace(in.Headline)
	if name == "" {
		name = boostName(h.briefTitle(ctx, asset.VersionID), in.Objective, start)
	}
	headline := h.launchHeadline(ctx, tid, asset.VersionID, in)
	id := uuid.New()
	l := stored{Plan: storedPlan{AdAccountConnID: acc.ID.String(), PageConnID: page.ID.String(), Currency: q.Currency,
		Budget: q.Budget, BudgetMode: q.BudgetMode, DailyBudget: q.DailyBudget, Days: q.Days,
		Start: start, End: end, Objective: objective, WhatsAppNumber: in.WhatsAppNumber,
		Countries: in.Countries, Cities: in.Cities, AgeMin: in.AgeMin, AgeMax: in.AgeMax, AssetID: asset.ID.String(), ExtraAssetIDs: extras, Message: strings.TrimSpace(in.Message),
		Headline: headline, Description: h.adDescription(ctx, tid, in.Description), Link: in.Link, Welcome: in.Welcome, PrivacyURL: strings.TrimSpace(in.PrivacyURL), LaunchCharged: q.LaunchCredits > 0, Dynamic: in.Dynamic, Interests: in.Interests},
		State: State{Stage: StageCampaign}}
	steps := boostSteps{
		create: func() error {
			c := h.DB.Campaign.Create().SetID(id).SetTenantID(tid).SetName(name).SetCampaignType("lead_gen").SetPlatform("meta").
				SetStatus(CampaignPending).SetCurrency(q.Currency).SetStartDate(l.Plan.Start).
				SetConnectedAccountID(acc.ID).SetCreativeVersionID(asset.VersionID).
				SetMetadata(map[string]any{"launch": l, "quote": q})
			if !end.IsZero() {
				// A boost with an end has a total; one that runs until paused has only its daily amount.
				c.SetEndDate(end).SetBudgetTotal(float64(q.Budget))
			}
			if q.BudgetMode == BudgetDaily {
				c.SetBudgetDaily(float64(q.DailyBudget))
			}
			return c.Exec(ctx)
		},
		activate: func() error {
			return h.DB.Campaign.UpdateOneID(id).SetStatus(CampaignLaunching).Exec(ctx)
		},
		discard: func() {
			if err := h.DB.Campaign.DeleteOneID(id).Exec(ctx); err != nil {
				h.Logger.Warn("unpaid boost draft not removed", zap.String("campaign", id.String()), zap.Error(err))
			}
		},
	}
	if q.LaunchCredits > 0 && h.Charge != nil {
		steps.charge = func() (bool, error) {
			return h.Charge(ctx, tid, int64(q.LaunchCredits), "ads-launch:"+id.String(), "Paid ad launch")
		}
	}
	switch err := commitBoost(ctx, steps); {
	case errors.Is(err, errNoCredits):
		httpapi.Error(w, http.StatusPaymentRequired, "credits_exhausted", fmt.Sprintf("A launch needs %d AI credits. Buy a bundle on your billing page to keep going.", q.LaunchCredits), nil)
		return
	case errors.Is(err, errCreditsUnavailable):
		httpapi.Error(w, http.StatusServiceUnavailable, "credits_unavailable", "AI credits could not be checked right now, try again shortly", nil)
		return
	case err != nil:
		h.Logger.Error("boost not committed", zap.String("campaign", id.String()), zap.Error(err))
		h.fail(w, err)
		return
	}
	row, err := h.DB.Campaign.Get(ctx, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, view(row))
}

// withinAgentCeiling refuses a boost of a video a paid autopilot agent made when this month's real
// spend of that agent's boosts (the stored ad metrics) plus this boost's budget would pass the
// agent's monthly ad ceiling (Sprint 20). The ceiling is the agent's, so only the main video's
// agent is checked: a boost's spend is counted against the agent of its main video. A video no
// agent made, or one made by an organic agent, has no ceiling. It writes the refusal and returns
// false; a read that fails refuses too, because a money cap is never passed on a guess.
// budget is in currency.
func (h *Handler) withinAgentCeiling(w http.ResponseWriter, r *http.Request, tid, versionID uuid.UUID, budget int64, currency string) bool {
	ctx := r.Context()
	if versionID == uuid.Nil {
		return true // a run without a video was made by no agent
	}
	ag, err := custom_agents.AgentOfVersion(ctx, h.DB, tid, versionID)
	if err != nil {
		h.Logger.Warn("boost: agent of video unreadable", zap.String("version", versionID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusServiceUnavailable, "ceiling_unavailable", "the ad ceiling of the agent that made this video could not be checked; try again shortly", nil)
		return false
	}
	if ag == nil {
		return true
	}
	cfg, _, err := custom_agents.ReadAutopilot(ag)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "ad_ceiling", fmt.Sprintf("the settings of the agent \"%s\" that made this video could not be read; open its settings and save them again", ag.Name), nil)
		return false
	}
	// The ceiling is in the agent's own ad account currency; the budget is counted in it too.
	capCur := firstNonEmpty(custom_agents.CapCurrency(ctx, h.DB, tid, cfg), h.tenantCurrency(ctx, tid))
	conv := func(ctx context.Context, amount float64, from, to string) (float64, error) {
		a, ok1 := h.kesPer(ctx, from)
		b, ok2 := h.kesPer(ctx, to)
		if !ok1 || !ok2 {
			return 0, errNoRate
		}
		return amount * a / b, nil
	}
	inCap, ok := h.convert(ctx, budget, firstNonEmpty(currency, capCur), capCur)
	if !ok && cfg.Paid {
		httpapi.Error(w, http.StatusServiceUnavailable, "ceiling_unavailable", "the exchange rate for the agent's monthly ad ceiling could not be read; try again shortly", nil)
		return false
	}
	ok, why, spent, err := custom_agents.AdCeilingCheck(ctx, h.DB, ag, cfg, inCap, time.Now(), capCur, conv)
	if err != nil {
		h.Logger.Warn("boost: agent ad spend unreadable", zap.String("agent", ag.ID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusServiceUnavailable, "ceiling_unavailable", "this month's ad spend could not be checked; try again shortly", nil)
		return false
	}
	if !ok {
		httpapi.Error(w, http.StatusConflict, "ad_ceiling",
			fmt.Sprintf("this video was made by your agent \"%s\", and %s; lower the budget or raise the agent's monthly ad ceiling", ag.Name, why),
			map[string]any{"agent_id": ag.ID.String(), "spent_this_month": spent, "monthly_ad_ceiling": cfg.MonthlyAdCap, "budget": inCap, "currency": capCur})
		return false
	}
	return true
}

// ConfirmPaid handles POST /api/v1/ads/boosts/{id}/paid: the client says they topped up on Meta
// (needed when Meta does not show the prepaid balance).
// @Summary Confirm the ad budget was paid on Meta
// @Tags Ads
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Campaign UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/boosts/{id}/paid [post]
func (h *Handler) ConfirmPaid(w http.ResponseWriter, r *http.Request) {
	_, c, _, ok := h.load(w, r)
	if !ok {
		return
	}
	if c.Status != CampaignLaunching {
		httpapi.Error(w, http.StatusConflict, "conflict", "this boost is not waiting for funds", nil)
		return
	}
	if err := markPaid(r.Context(), h.DB, c.ID, time.Now()); err != nil {
		h.fail(w, err)
		return
	}
	h.get(w, r, c.ID)
}

// Pause handles POST /api/v1/ads/boosts/{id}/pause: a live boost is paused on Meta; one still
// launching stops before going live.
// @Summary Pause a boost
// @Tags Ads
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Campaign UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/boosts/{id}/pause [post]
func (h *Handler) Pause(w http.ResponseWriter, r *http.Request) {
	tid, c, l, ok := h.load(w, r)
	if !ok {
		return
	}
	if h.CanLaunch != nil && !h.CanLaunch(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can pause ads", nil)
		return
	}
	if c.Status == CampaignActive && l.State.CampaignID != "" {
		acc, err := h.account(r.Context(), tid, l.Plan.AdAccountConnID, "meta_ad_account")
		if err != nil {
			httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect the ad account to pause it", nil)
			return
		}
		tok, err := h.token(r.Context(), acc)
		if err == nil {
			err = h.Meta.SetStatus(r.Context(), tok, l.State.CampaignID, "PAUSED")
		}
		if err != nil {
			httpapi.Error(w, http.StatusBadGateway, "pause_failed", "Meta did not pause the campaign: "+err.Error(), nil)
			return
		}
	}
	if _, err := h.DB.Campaign.Update().Where(campaign.IDEQ(c.ID), campaign.StatusIn(CampaignLaunching, CampaignActive)).
		SetStatus(CampaignPaused).Save(r.Context()); err != nil {
		h.fail(w, err)
		return
	}
	h.get(w, r, c.ID)
}

// errNotResumable explains why a boost cannot be resumed.
type errNotResumable string

func (e errNotResumable) Error() string { return string(e) }

// resumable reports whether a boost can be switched back on at Meta: it must be paused and have
// gone live (a Meta campaign id). One paused before going live has nothing on Meta to resume.
func resumable(status, metaCampaignID string) error {
	switch {
	case status != CampaignPaused:
		return errNotResumable("only a paused boost can be resumed")
	case metaCampaignID == "":
		return errNotResumable("this boost was paused before it went live; start a new boost instead")
	}
	return nil
}

// ContinueLaunch puts a boost that was paused before it went live back to launching: the worker
// carries on from the step it had reached. Its campaign on Meta alone would run nothing, since the
// ad set and the ad are still paused there.
func ContinueLaunch(ctx context.Context, db *ent.Client, id uuid.UUID) error {
	return db.Campaign.Update().Where(campaign.IDEQ(id), campaign.StatusEQ(CampaignPaused)).SetStatus(CampaignLaunching).Exec(ctx)
}

// Resume handles POST /api/v1/ads/boosts/{id}/resume: a paused boost that went live is switched
// back on at Meta, then marked active so the insights job and auto-pause watch it again. One paused
// before it went live carries on with its launch.
// @Summary Resume a paused boost
// @Tags Ads
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Campaign UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads/boosts/{id}/resume [post]
func (h *Handler) Resume(w http.ResponseWriter, r *http.Request) {
	tid, c, l, ok := h.load(w, r)
	if !ok {
		return
	}
	if h.CanLaunch != nil && !h.CanLaunch(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can resume ads", nil)
		return
	}
	if left := Unfinished(c); c.Status == CampaignPaused && left != nil && !left.Failed {
		if err := ContinueLaunch(r.Context(), h.DB, c.ID); err != nil {
			h.fail(w, err)
			return
		}
		h.get(w, r, c.ID)
		return
	}
	if err := resumable(c.Status, l.State.CampaignID); err != nil {
		httpapi.Error(w, http.StatusConflict, "not_resumable", err.Error(), nil)
		return
	}
	acc, err := h.account(r.Context(), tid, l.Plan.AdAccountConnID, "meta_ad_account")
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect the ad account to resume it", nil)
		return
	}
	tok, err := h.token(r.Context(), acc)
	if err == nil {
		err = h.Meta.SetStatus(r.Context(), tok, l.State.CampaignID, "ACTIVE")
	}
	if err != nil {
		h.Logger.Warn("meta resume failed", zap.String("campaign", c.ID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "resume_failed", "Meta did not resume the campaign; try again", nil)
		return
	}
	if _, err := h.DB.Campaign.Update().Where(campaign.IDEQ(c.ID), campaign.StatusEQ(CampaignPaused)).
		SetStatus(CampaignActive).Save(r.Context()); err != nil {
		h.fail(w, err)
		return
	}
	h.get(w, r, c.ID)
}

// Get handles GET /api/v1/ads/boosts/{id}.
// @Summary A boost with its launch progress
// @Tags Ads
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Campaign UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/boosts/{id} [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	_, c, _, ok := h.load(w, r)
	if !ok {
		return
	}
	httpapi.JSON(w, http.StatusOK, view(c))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	c, err := h.DB.Campaign.Get(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, view(c))
}

func view(c *ent.Campaign) map[string]any {
	out := map[string]any{"id": c.ID.String(), "name": c.Name, "status": c.Status, "budget": c.BudgetTotal, "currency": c.Currency,
		"start_date": c.StartDate, "end_date": c.EndDate}
	if c.BudgetDaily != nil {
		out["budget_daily"] = c.BudgetDaily
	}
	if l, ok := c.Metadata["launch"].(map[string]any); ok {
		out["launch"] = l["state"]
	}
	if q, ok := c.Metadata["quote"]; ok {
		out["quote"] = q
	}
	// retryable: the campaign page's "Try again" calls POST /ads/boosts/{id}/retry only when the
	// boost failed while launching at a step it can resume from (the same rule as Retry).
	l := launchOf(c)
	out["retryable"] = retryable(c.Status, l.State) == nil
	// A failed launch says what gets it running: the steps and the page they are done on.
	if m := RemedyOf(c); m != nil {
		out["remedy"] = m
	}
	// What Change goal starts from (change_goal.go).
	if g := goalOf(l.Plan.Objective); g != "" {
		out["goal"], out["message"], out["link"], out["privacy_url"] = g, l.Plan.Message, l.Plan.Link, l.Plan.PrivacyURL
		out["headline"] = l.Plan.Headline
	}
	// Change text shows while nothing of the ad has run (change_text.go).
	out["text_changeable"] = canChangeText(c, l.State)
	return out
}

// launchOf is the boost's stored launch (campaign metadata "launch").
func launchOf(c *ent.Campaign) stored {
	var l stored
	if b, err := json.Marshal(c.Metadata["launch"]); err == nil {
		_ = json.NewDecoder(bytes.NewReader(b)).Decode(&l)
	}
	return l
}

func (h *Handler) load(w http.ResponseWriter, r *http.Request) (uuid.UUID, *ent.Campaign, stored, bool) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return uuid.Nil, nil, stored{}, false
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid id", nil)
		return uuid.Nil, nil, stored{}, false
	}
	c, err := h.DB.Campaign.Query().Where(campaign.IDEQ(id), campaign.TenantIDEQ(tid), campaign.PlatformEQ("meta")).Only(r.Context())
	if err != nil {
		h.fail(w, err)
		return uuid.Nil, nil, stored{}, false
	}
	return tid, c, launchOf(c), true
}

func (h *Handler) account(ctx context.Context, tid uuid.UUID, connID, accountType string) (*ent.ConnectedAccount, error) {
	id, err := uuid.Parse(connID)
	if err != nil {
		return nil, err
	}
	return h.DB.ConnectedAccount.Query().
		Where(connectedaccount.IDEQ(id), connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ(accountType), connectedaccount.StatusEQ("active")).
		Only(ctx)
}

func (h *Handler) token(ctx context.Context, a *ent.ConnectedAccount) (string, error) {
	if h.Keys == nil || a.TokenCiphertext == "" {
		return "", fmt.Errorf("no token")
	}
	return h.Keys.Decrypt(ctx, a.TokenCiphertext)
}

func tenantOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return uuid.Nil, false
	}
	return id, true
}

// useRefused answers brandimages.CheckUse.
func (h *Handler) useRefused(w http.ResponseWriter, err error) {
	if errors.Is(err, brandimages.ErrFaceUse) {
		httpapi.Error(w, http.StatusConflict, "consent_ended", err.Error(), nil)
		return
	}
	h.fail(w, err)
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	if ent.IsNotFound(err) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "not found", nil)
		return
	}
	h.Logger.Error("ads request failed", zap.Error(err))
	httpapi.Error(w, http.StatusInternalServerError, "internal_error", "something went wrong", nil)
}

// maxExtraCreatives is how many extra videos a boost may run beside its main one.
const maxExtraCreatives = 2

// ResumeAd handles POST /api/v1/ads/boosts/{id}/ads/{ad_id}/resume: the owner switches back on an
// ad the budget optimiser paused (the undo in its email). Only an ad of this boost may be resumed;
// the optimiser never judges it again.
func (h *Handler) ResumeAd(w http.ResponseWriter, r *http.Request) {
	tid, c, l, ok := h.load(w, r)
	if !ok {
		return
	}
	if h.CanLaunch != nil && !h.CanLaunch(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can resume ads", nil)
		return
	}
	adID := chi.URLParam(r, "ad_id")
	if !boostOwnsAd(l.State, adID) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "this ad is not part of the boost", nil)
		return
	}
	acc, err := h.account(r.Context(), tid, l.Plan.AdAccountConnID, "meta_ad_account")
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect the ad account to resume it", nil)
		return
	}
	tok, err := h.token(r.Context(), acc)
	if err == nil {
		err = h.Meta.SetStatus(r.Context(), tok, adID, "ACTIVE")
	}
	if err != nil {
		h.Logger.Warn("meta ad resume failed", zap.String("campaign", c.ID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "resume_failed", "Meta did not switch the ad back on; try again", nil)
		return
	}
	h.get(w, r, c.ID)
}

// boostOwnsAd reports whether adID is the boost's main ad or one of its extras.
func boostOwnsAd(st State, adID string) bool {
	if adID == "" {
		return false
	}
	if st.AdID == adID {
		return true
	}
	for _, x := range st.Extras {
		if x.AdID == adID {
			return true
		}
	}
	return false
}

// Retry handles POST /api/v1/ads/boosts/{id}/retry: a failed launch starts again at the step it
// stopped at, keeping what Meta already made (the campaign, ad set and video are not made twice). One
// whose campaign or ad set was archived or deleted on Meta is made again, with the same days and budget.
// A boost Meta disapproved, or one that never started, is not retried: a new boost is made instead.
// @Summary Try a failed boost again
// @Tags Ads
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Campaign UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/boosts/{id}/retry [post]
func (h *Handler) Retry(w http.ResponseWriter, r *http.Request) {
	tid, c, l, ok := h.load(w, r)
	if !ok {
		return
	}
	if h.CanLaunch != nil && !h.CanLaunch(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can launch ads", nil)
		return
	}
	if err := retryable(c.Status, l.State); err != nil {
		httpapi.Error(w, http.StatusConflict, "not_retryable", err.Error(), nil)
		return
	}
	if archivedOnMeta(l.State.Error) {
		// Meta takes nothing into an archived or deleted ad set, so the same ad is made from the start.
		saved, err := saveGoal(r.Context(), h.DB, c, restarted(l, l.Plan, time.Now().UTC()), CampaignLaunching)
		if err != nil {
			h.fail(w, err)
			return
		}
		if !saved {
			httpapi.Error(w, http.StatusConflict, "not_retryable", "this boost changed in the meantime: open it again", nil)
			return
		}
		h.get(w, r, c.ID)
		return
	}
	l = resumed(l, time.Now().UTC())
	u := h.DB.Campaign.Update().Where(campaign.IDEQ(c.ID), campaign.StatusEQ(CampaignFailed)).SetStatus(CampaignLaunching).SetStartDate(l.Plan.Start)
	if !l.Plan.End.IsZero() {
		u.SetEndDate(l.Plan.End)
	}
	n, err := u.Save(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	if n == 0 {
		// A second press: the first one's launch may have made the ad by now, and this older copy of
		// its progress must not be written over that.
		httpapi.Error(w, http.StatusConflict, "not_retryable", "this boost changed in the meantime: open it again", nil)
		return
	}
	if err := SaveLaunch(r.Context(), h.DB, c.ID, l, CampaignLaunching); err != nil {
		h.fail(w, err)
		return
	}
	h.get(w, r, c.ID)
}

// resumed is a failed launch that carries on at the step it stopped at. Nothing of it ran yet, so its
// days count from now: an ad for 7 days that waited 5 days for its owner would otherwise spend the
// whole budget in the last 2, or find that its end has passed.
func resumed(l stored, now time.Time) stored {
	l.State.Stage, l.State.FailedAt, l.State.Error, l.State.Said, l.State.Attempts = l.State.FailedAt, "", "", nil, 0
	l.State.NextAt = now
	if late := now.Sub(l.Plan.Start); late > 0 && !l.Plan.Start.IsZero() {
		l.Plan.Start = now
		if !l.Plan.End.IsZero() {
			l.Plan.End = l.Plan.End.Add(late)
			l.State.MoveEnd = l.State.AdSetID != ""
		}
	}
	return l
}

// retryable reports whether a failed launch can start again where it stopped.
func retryable(status string, st State) error {
	switch {
	case status != CampaignFailed || st.Stage != StageFailed:
		return errNotResumable("only a boost that failed while launching can be tried again")
	case st.FailedAt == "":
		return errNotResumable("start a new boost instead: this one stopped before it could be resumed")
	case st.FailedAt == StageReview && (st.Review == "DISAPPROVED" || st.Review == "WITH_ISSUES"):
		// Meta read the ad and said no: the same ad gets the same answer. A review that could not be
		// read is no such answer and is tried again.
		return errNotResumable("Meta did not approve this ad: change the text it names with Change text, or start a new boost with another video")
	}
	return nil
}

// LaunchLeft is a boost whose launch is not finished: everything of it on Meta is still paused, and
// switching its campaign on there would run nothing.
type LaunchLeft struct {
	Stage  string // the step it is at, or stopped at
	Failed bool
	// CanRetry: Try again (POST /ads/boosts/{id}/retry) carries on from there.
	CanRetry bool
	Why      string // the last error, "" when there is none
	// Remedy is what gets a failed one running, nil for one that has not failed.
	Remedy *Remedy
}

// Unfinished is what is left of a campaign's launch; nil for one that went live or is no boost.
func Unfinished(c *ent.Campaign) *LaunchLeft {
	st := launchOf(c).State
	if st.Stage == "" || st.Stage == StageLive || c.Status == CampaignPending {
		return nil
	}
	left := &LaunchLeft{Stage: st.Stage, Why: st.Error}
	if st.Stage == StageFailed {
		left.Stage, left.Failed, left.CanRetry = st.FailedAt, true, retryable(c.Status, st) == nil
		left.Remedy = RemedyOf(c)
	}
	return left
}
