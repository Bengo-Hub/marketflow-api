package adsmanager

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
)

// BoostPreset is what the Boost dialog starts with, from the same settings a WhatsApp boost uses.
type BoostPreset struct {
	AdAccountConnID string `json:"ad_account_connected_id,omitempty"`
	PageConnID      string `json:"page_connected_id,omitempty"`
	// Objective is the goal the dialog starts with (goal.go). GoalNote says why it is not the default
	// one, and LeadTermsURL is set when the Page's owner must accept Meta's lead ads terms first.
	Objective    string `json:"objective"`
	GoalNote     string `json:"goal_note,omitempty"`
	LeadTermsURL string `json:"lead_terms_url,omitempty"`
	// WhatsAppLinkURL is where the Page's WhatsApp number is linked, which ads that open WhatsApp need.
	// WhatsAppMissing: Meta lately refused an ad of this Page because it has none.
	WhatsAppLinkURL string `json:"whatsapp_link_url,omitempty"`
	WhatsAppMissing bool   `json:"whatsapp_missing,omitempty"`
	Days            int    `json:"days"`
	// Budgets is the default budget per ad account, in that account's own currency; an account whose
	// rate cannot be read is missing.
	Budgets map[string]int64 `json:"budgets"`
	Message string           `json:"message"`
	// Link is the ad's lead page, PrivacyURL the business's own policy ("" when it has none).
	Link          string `json:"link"`
	PrivacyURL    string `json:"privacy_url"`
	PrivacyPrompt string `json:"privacy_prompt,omitempty"`
	// Cities is where the ad shows from the start: the business's own city with a radius. Empty with
	// a Place means Meta could not be asked or does not know the name, so the owner searches for it;
	// empty without one means the whole country.
	Cities []meta.GeoCity `json:"cities"`
	// Place is the business's town as its profile or head office gives it ("" when none is known).
	Place string `json:"place,omitempty"`
	// RadiusKm, RadiusMinKm and RadiusMaxKm are the default distance around a place and its limits.
	RadiusKm    int `json:"radius_km"`
	RadiusMinKm int `json:"radius_min_km"`
	RadiusMaxKm int `json:"radius_max_km"`
	// AgeMin is 18 for a sign-up form, which collects personal data.
	AgeMin int `json:"age_min"`
}

// adultAge is the youngest a boost reaches: a sign-up form collects names and phone numbers, and a
// child's data needs a parent's consent (Kenya Data Protection Act, Meta's lead ad terms).
const adultAge = 18

// privacyPrompt is shown while the business has no privacy policy link of its own.
const privacyPrompt = "Add your own privacy policy link in Settings, Public profile. Meta shows it on lead forms and needs your business's own policy."

// adLink is the ad's lead page link for a paid ad on a platform ("" without one).
func (h *Handler) adLink(ctx context.Context, v *ent.CreativeVersion, source string) string {
	if h.AdLink == nil {
		return ""
	}
	return h.AdLink(ctx, v, source)
}

// boostLink is a boost's link: the ad copy's own, else the ad's lead page.
func (h *Handler) boostLink(ctx context.Context, v *ent.CreativeVersion) string {
	if l := str(v.Copy["link"]); l != "" {
		return l
	}
	return h.adLink(ctx, v, "facebook")
}

// BoostPresetFor handles GET /api/v1/ads/boost-preset?version_id=.
// @Summary What the Boost dialog starts with
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param version_id query string true "Version UUID"
// @Success 200 {object} BoostPreset
// @Security bearerAuth
// @Router /ads/boost-preset [get]
func (h *Handler) BoostPresetFor(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	vid, err := uuid.Parse(r.URL.Query().Get("version_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "version_id is required", nil)
		return
	}
	v, err := h.DB.CreativeVersion.Query().Where(creativeversion.IDEQ(vid), creativeversion.TenantIDEQ(tid)).Only(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	// The ad text may be written now (creative.AdText waits up to 12 s for the writer), so it is read
	// next to the rest and the answer may take longer than the server's write timeout.
	extendDeadline(w, planDeadline)
	d := h.waBoostDefaults(ctx, tid)
	text := make(chan string, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				h.Logger.Error("boost preset: ad text failed", zap.Any("panic", rec))
				text <- postcaption.Words(v.Copy)
			}
		}()
		text <- h.adText(ctx, v)
	}()
	p := BoostPreset{Objective: d.Objective, Days: d.Days, Budgets: map[string]int64{}, Link: h.boostLink(ctx, v),
		Cities: []meta.GeoCity{}, AgeMin: adultAge, Place: h.homeCity(ctx, tid),
		RadiusKm: h.localRadius(ctx, 0), RadiusMinKm: MinLocalRadiusKm, RadiusMaxKm: MaxLocalRadiusKm}
	accs, err := h.adUsable(ctx, tid, adaccounts.Meta, d.AdAccountConnID)
	if err != nil {
		h.fail(w, err)
		return
	}
	for i, a := range accs {
		if i == 0 {
			p.AdAccountConnID = a.ID.String()
		}
		if n, err := h.budgetIn(ctx, d.BudgetKES, accountCurrency(a)); err == nil {
			p.Budgets[a.ID.String()] = n
		}
	}
	pages, err := h.DB.ConnectedAccount.Query().
		Where(connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ("facebook_page"), connectedaccount.StatusEQ("active")).
		Order(ent.Asc(connectedaccount.FieldDisplayName)).Limit(50).All(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	terms := make(chan *bool, 1) // read next to the place below: both ask Meta
	pg := pickPage(pages, d.PageConnID)
	if pg != nil {
		p.PageConnID = pg.ID.String()
	}
	go func() { terms <- h.leadTerms(ctx, pg) }()
	country := "KE"
	if t, err := h.DB.Tenant.Get(ctx, tid); err == nil {
		country = countryCodes(t)[0]
		if h.PrivacyURL != nil {
			p.PrivacyURL = h.PrivacyURL(t)
		}
		// The platform's general policy stands in until the business adds its own: say so.
		if own, _ := t.Metadata["privacy_url"].(string); strings.TrimSpace(own) == "" {
			p.PrivacyPrompt = privacyPrompt
		}
	}
	if p.PrivacyURL == "" {
		p.PrivacyPrompt = privacyPrompt
	}
	if c, ok := h.localCity(ctx, tid, p.Place, p.AdAccountConnID, country); ok {
		p.Cities = append(p.Cities, c)
	}
	accepted := <-terms
	if accepted != nil && !*accepted {
		p.LeadTermsURL = LeadTermsURL
	}
	p.WhatsAppMissing, p.WhatsAppLinkURL = metalock.NoWhatsApp(pg, time.Now()), WhatsAppLinkURL
	p.Objective, p.GoalNote = startGoal(p.Objective, formProblem(accepted, p.PrivacyURL), p.WhatsAppMissing, p.Link)
	p.Message = <-text
	httpapi.JSON(w, http.StatusOK, p)
}

// BoostAudience is where a boost's Advantage+ audience starts.
type BoostAudience struct {
	// Applies is false when the business or its plan has Advantage+ audience or the interests off;
	// the ad then shows to everybody in its area and age.
	Applies bool `json:"applies"`
	// Interests is null when they could not be found now: a boost sent without the field finds them
	// at launch, while an empty list sent back means the owner wants none.
	Interests []meta.Interest `json:"interests"`
}

// BoostAudienceFor handles GET /api/v1/ads/boost-audience?version_id=&ad_account_id=: the interests
// the Boost dialog shows. It is its own request because finding them the first time takes seconds.
// @Summary Interests a boost's audience starts from
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param version_id query string true "Version UUID"
// @Param ad_account_id query string true "connected Meta ad account id"
// @Success 200 {object} BoostAudience
// @Security bearerAuth
// @Router /ads/boost-audience [get]
func (h *Handler) BoostAudienceFor(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	vid, err := uuid.Parse(r.URL.Query().Get("version_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "version_id is required", nil)
		return
	}
	v, err := h.DB.CreativeVersion.Query().Where(creativeversion.IDEQ(vid), creativeversion.TenantIDEQ(tid)).Only(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	var out BoostAudience
	if _, audience := metaAutomation(ctx, h.DB, h.Gate, tid); h.Interests == nil || !*audience || !adinterests.On(ctx, h.DB, tid) {
		httpapi.JSON(w, http.StatusOK, out)
		return
	}
	out.Applies = true
	acc, err := h.account(ctx, tid, r.URL.Query().Get("ad_account_id"), "meta_ad_account")
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_account", "choose a connected ad account", nil)
		return
	}
	extendDeadline(w, planDeadline)
	if tok, err := h.token(ctx, acc); err == nil {
		out.Interests = h.Interests.For(ctx, v, tok)
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// adText is the Boost dialog's ad text: the written primary text, else the ad's own words.
func (h *Handler) adText(ctx context.Context, v *ent.CreativeVersion) string {
	if h.AdText != nil {
		if s := h.AdText(ctx, v); s != "" {
			return s
		}
	}
	return postcaption.Words(v.Copy)
}
