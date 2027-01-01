package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/adlinks"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/googlefirst"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// GoogleVideoNote is what the campaign page says about the videos Google makes (Help 16430641 and
// YouTube's terms, read 2026-12-01).
const GoogleVideoNote = "Videos Google makes for this campaign live on a Google-owned YouTube channel. Google does not let anyone download them, so they stay on Google and MarketFlow does not copy them."

// assetLimits is Google's most per asset group for each field type (asset-requirements and the
// Help page, read 2026-12-01).
var assetLimits = map[string]int{"YOUTUBE_VIDEO": 15, "MARKETING_IMAGE": 20, "SQUARE_MARKETING_IMAGE": 20, "PORTRAIT_MARKETING_IMAGE": 20,
	"LOGO": 5, "LANDSCAPE_LOGO": 5, "HEADLINE": 15, "LONG_HEADLINE": 5, "DESCRIPTION": 5}

// Count is ours and Google's assets of one field type against Google's limit.
type Count struct {
	Ours   int `json:"ours"`
	Google int `json:"google"`
	Limit  int `json:"limit"`
}

// Need is one kind of asset that keeps an asset group from Google's "Excellent".
type Need struct {
	Field string `json:"field"`
	Have  int    `json:"have"`
	Want  int    `json:"want"`
}

// excellentNeeds is what Google asks for before it rates a Performance Max asset group "Excellent"
// (Google Ads help 17091269, read 2026-12-28), in the order the owner reads it. The videos are the
// business's own, 10 seconds or more, one each in wide, square and tall.
var excellentNeeds = []Need{{Field: "YOUTUBE_VIDEO", Want: 3}, {Field: "MARKETING_IMAGE", Want: 4}, {Field: "SQUARE_MARKETING_IMAGE", Want: 4},
	{Field: "PORTRAIT_MARKETING_IMAGE", Want: 2}, {Field: "LOGO", Want: 1}, {Field: "LANDSCAPE_LOGO", Want: 1},
	{Field: "HEADLINE", Want: 11}, {Field: "LONG_HEADLINE", Want: 2}, {Field: "DESCRIPTION", Want: 4}}

// missingFor lists what a group still needs. Only our own videos count for Google's rating.
func missingFor(counts map[string]Count) []Need {
	out := []Need{}
	for _, n := range excellentNeeds {
		c := counts[n.Field]
		n.Have = c.Ours
		if n.Field != "YOUTUBE_VIDEO" {
			n.Have += c.Google
		}
		if n.Have < n.Want {
			out = append(out, n)
		}
	}
	return out
}

// ThemeView is one search theme and Google's review of it.
type ThemeView struct {
	Text               string   `json:"text"`
	ApprovalStatus     string   `json:"approval_status"`
	DisapprovalReasons []string `json:"disapproval_reasons,omitempty"`
}

// GroupAssetsView is one asset group as the campaign page shows it.
type GroupAssetsView struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	AdStrength      string            `json:"ad_strength"`
	Status          string            `json:"status"`             // ENABLED or PAUSED
	Approval        string            `json:"approval,omitempty"` // Google's review of the whole group, when it holds it back
	Missing         []Need            `json:"missing"`            // for Google's "Excellent"
	Counts          map[string]Count  `json:"counts"`
	Assets          []google.AssetRow `json:"assets"`
	SearchThemes    SearchThemesView  `json:"search_themes"`
	AudienceSignals int               `json:"audience_signals"`
}

// SearchThemesView is a group's search themes against Google's 50.
type SearchThemesView struct {
	Count int         `json:"count"`
	Limit int         `json:"limit"`
	Items []ThemeView `json:"items"`
}

// assetsView folds a campaign's groups and signals into the page's view.
// brand is what the campaign itself carries: with brand guidelines on, its logos serve in every group.
func assetsView(groups []google.GroupDetail, signals []google.Signal, brand []google.AssetRow) []GroupAssetsView {
	out := make([]GroupAssetsView, 0, len(groups))
	for _, g := range groups {
		g.Assets = append(append([]google.AssetRow{}, g.Assets...), brand...)
		v := GroupAssetsView{ID: g.ID, Name: g.Name, AdStrength: g.AdStrength, Status: g.Status, Approval: g.Approval, Counts: map[string]Count{}, Assets: g.Assets,
			SearchThemes: SearchThemesView{Limit: google.MaxSearchThemes, Items: []ThemeView{}}}
		for f, l := range assetLimits {
			v.Counts[f] = Count{Limit: l}
		}
		for _, a := range g.Assets {
			c, ok := v.Counts[a.FieldType]
			if !ok {
				continue
			}
			if a.Source == google.SourceGoogle {
				c.Google++
			} else {
				c.Ours++
			}
			v.Counts[a.FieldType] = c
		}
		v.Missing = missingFor(v.Counts)
		for _, s := range signals {
			if s.GroupID != g.ID {
				continue
			}
			if s.Theme != "" {
				v.SearchThemes.Items = append(v.SearchThemes.Items, ThemeView{Text: s.Theme, ApprovalStatus: s.ApprovalStatus, DisapprovalReasons: s.DisapprovalReasons})
			} else if s.Audience != "" {
				v.AudienceSignals++
			}
		}
		v.SearchThemes.Count = len(v.SearchThemes.Items)
		out = append(out, v)
	}
	return out
}

// GoogleAssets handles GET /api/v1/ads-setup/google/assets?account_id=&campaign_id=: every asset of
// the campaign's asset groups, ours and Google-made, with counts against Google's limits, search
// themes and their review, audience signals, the campaign's asset automation, the note on Google's
// own videos and what the plan does not include.
// @Summary A Google campaign's assets: ours and Google-made, search themes and signals
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param account_id query string true "Connected Google Ads account id"
// @Param campaign_id query string true "Google campaign id"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads-setup/google/assets [get]
func (h *Handler) GoogleAssets(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(r.URL.Query().Get("account_id"))
	camp := r.URL.Query().Get("campaign_id")
	if err != nil || !digitsOnly(camp) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "account_id and a numeric campaign_id are required", nil)
		return
	}
	ctx := r.Context()
	a, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.IDEQ(id), connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ(typeGoogle)).Only(ctx)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "Google Ads account not found", nil)
		return
	}
	ads, err := h.googleAds(ctx, a)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "reconnect", "connect the Google Ads account again in Settings, Integrations", nil)
		return
	}
	httpapi.AllowLongWork(w, 55*time.Second)
	// Everything but the groups is extra: the assets still show without it. The reads run side by
	// side, because Google takes about a second for each.
	var (
		groups                                  []google.GroupDetail
		signals                                 []google.Signal
		brands                                  map[string]google.CampaignBrand
		automation                              []google.CampaignAutomation
		links                                   google.CampaignLinks
		extras                                  []google.Extra
		made                                    []google.AssetRow
		groupsErr, linksErr, extrasErr, madeErr error
	)
	together(
		func() { groups, groupsErr = ads.CampaignAssets(ctx, a.ExternalID, camp) },
		func() { signals, _ = ads.Signals(ctx, a.ExternalID, camp) },
		func() { brands, _ = ads.CampaignBrands(ctx, a.ExternalID, camp) },
		func() { automation, _ = ads.AutomationSettings(ctx, a.ExternalID) },
		func() { links, linksErr = ads.CampaignLinks(ctx, a.ExternalID, camp) },
		func() { extras, extrasErr = ads.CampaignExtras(ctx, a.ExternalID, camp) },
		func() { made, madeErr = ads.AutomaticAssets(ctx, a.ExternalID) },
	)
	if errors.Is(groupsErr, google.ErrSignInEnded) {
		httpapi.Error(w, http.StatusConflict, "reconnect", groupsErr.Error(), nil)
		return
	}
	if groupsErr != nil {
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "Google did not answer: "+safeErr(groupsErr), nil)
		return
	}
	resp := map[string]any{"campaign_id": camp, "groups": assetsView(groups, signals, brands[camp].Assets), "video_note": GoogleVideoNote,
		"read_at":    time.Now().UTC(), // straight from Google, never from a copy
		"share_mode": ShareMode(ctx, h.DB, tid), "locked": h.Gate.Locked(ctx, tid),
		// Where the owner changes or appeals an item Google's review limits.
		"groups_link": adlinks.GoogleAssetGroups(a.ExternalID, camp), "policy_link": adlinks.Google("policymanager", a.ExternalID),
		// How many of our own YouTube videos each group links, and whose setting it is.
		"videos":         h.campaignVideos(ctx, a, camp),
		"want_sitelinks": svcconfig.Int(ctx, h.DB, tid, KeyWantSitelinks, 6, 2, 20)}
	for _, c := range automation {
		if c.ID == camp {
			resp["automation"] = c.Settings
		}
	}
	// Where the campaign keeps its links (read only): a group made in Google Ads may show none.
	if linksErr == nil {
		resp["links"] = links
	} else {
		resp["links_error"] = safeErr(linksErr)
	}
	// Left out when unread, so the page never takes "unknown" for "none".
	if extrasErr == nil {
		resp["extras"] = extras
	} else {
		h.Logger.Warn("google campaign extras not read", zap.String("campaign", camp), zap.Error(extrasErr))
	}
	if madeErr == nil {
		resp["google_made"] = made
	} else {
		h.Logger.Warn("google-made assets not read", zap.String("account", a.ID.String()), zap.Error(madeErr))
	}
	httpapi.JSON(w, http.StatusOK, resp)
}

// Preference keys the business sets for itself (the tenant's service_config row).
const (
	KeyMetaCreative    = "ads.meta.advantage_creative" // on (default) or off
	KeyMetaAudience    = "ads.meta.advantage_audience" // on (default) or off
	KeyTikTokSmart     = "ads.tiktok.smart_creative"   // on (default) or off
	KeyTikTokTargeting = "ads.tiktok.smart_targeting"  // on (default) or off
)

// Preferences are the business's ad automation choices.
type Preferences struct {
	GoogleImagesShare string `json:"google_images_share"`
	// GoogleRecommendations is auto (no-spend recommendations apply on their own with Undo) or
	// approve (they wait for the owner like the rest).
	GoogleRecommendations string `json:"google_recommendations"`
	MetaAdvantageCreative bool   `json:"meta_advantage_creative"`
	MetaAdvantageAudience bool   `json:"meta_advantage_audience"`
	TikTokSmartCreative   bool   `json:"tiktok_smart_creative"`
	TikTokSmartTargeting  bool   `json:"tiktok_smart_targeting"`
	// GoogleFirst is Google-first mode (googlefirst.Key): Google gets what the business already
	// has and makes the rest, and Run ads needs no Studio video for Google.
	GoogleFirst bool `json:"google_first"`
	// GoogleFirstAllPictures sends every Brand images and website picture in Google-first mode,
	// people in them included (owner, 2026-12-07); off keeps pictures of a person out.
	GoogleFirstAllPictures bool `json:"google_first_all_pictures"`
	// AutoSetup: MarketFlow makes the free set-up fixes by itself (auto_setup.go).
	AutoSetup bool          `json:"auto_setup"`
	Locked    []adtier.Lock `json:"locked,omitempty"`
}

// freeSwitches are the switches no plan locks: Google-first mode's and the automatic set-up.
var freeSwitches = map[string]string{"google_first": googlefirst.Key, "google_first_all_pictures": googlefirst.KeyAllPictures, "auto_setup": KeyAutoFix}

// prefSwitches maps each switch to its key.
var prefSwitches = map[string]string{"meta_advantage_creative": KeyMetaCreative, "meta_advantage_audience": KeyMetaAudience,
	"tiktok_smart_creative": KeyTikTokSmart, "tiktok_smart_targeting": KeyTikTokTargeting}

func (h *Handler) preferences(ctx context.Context, tid uuid.UUID) Preferences {
	p := Preferences{GoogleImagesShare: ShareMode(ctx, h.DB, tid), GoogleRecommendations: RecMode(ctx, h.DB, tid), MetaAdvantageCreative: on(ctx, h.DB, tid, KeyMetaCreative),
		MetaAdvantageAudience: on(ctx, h.DB, tid, KeyMetaAudience), TikTokSmartCreative: on(ctx, h.DB, tid, KeyTikTokSmart),
		TikTokSmartTargeting: on(ctx, h.DB, tid, KeyTikTokTargeting), GoogleFirst: googlefirst.On(ctx, h.DB, tid),
		AutoSetup: on(ctx, h.DB, tid, KeyAutoFix)}
	// The pictures switch keeps its own value while Google-first mode is off, so the page shows it.
	p.GoogleFirstAllPictures = !strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, h.DB, tid, googlefirst.KeyAllPictures)), "off")
	// A switch the plan does not include is locked under its own name, so the page can say which plan adds it.
	if !h.Gate.Has(ctx, tid, adtier.AutoOptimise) {
		l := adtier.LockOf(adtier.AutoOptimise)
		for name := range prefSwitches {
			p.Locked = append(p.Locked, adtier.Lock{Feature: name, Plan: l.Plan, Label: l.Label})
		}
		p.MetaAdvantageCreative, p.MetaAdvantageAudience, p.TikTokSmartCreative, p.TikTokSmartTargeting = false, false, false, false
	}
	if !h.Gate.Has(ctx, tid, adtier.GoogleImages) {
		l := adtier.LockOf(adtier.GoogleImages)
		p.Locked = append(p.Locked, adtier.Lock{Feature: "google_images_share", Plan: l.Plan, Label: l.Label})
	}
	return p
}

// GetPreferences handles GET /api/v1/ads-setup/preferences.
// @Summary The business's ad automation choices
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} Preferences
// @Security bearerAuth
// @Router /ads-setup/preferences [get]
func (h *Handler) GetPreferences(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	httpapi.JSON(w, http.StatusOK, h.preferences(r.Context(), tid))
}

// PutPreferences handles PUT /api/v1/ads-setup/preferences (owner or admin): any of
// google_images_share (approve | auto) and the four switches; the full choices come back.
// @Summary Change the business's ad automation choices
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param body body map[string]interface{} true "google_images_share, google_recommendations (auto or approve), meta_advantage_creative, meta_advantage_audience, tiktok_smart_creative, tiktok_smart_targeting, google_first, google_first_all_pictures, auto_setup"
// @Success 200 {object} Preferences
// @Failure 402 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads-setup/preferences [put]
func (h *Handler) PutPreferences(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	var in map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	ctx := r.Context()
	set := map[string]string{}
	for name, v := range in {
		switch name {
		case "google_images_share":
			s, _ := v.(string)
			if s != ShareApprove && s != ShareAuto {
				httpapi.Error(w, http.StatusBadRequest, "invalid_value", "google_images_share is approve or auto", nil)
				return
			}
			if s == ShareAuto && !h.Gate.Has(ctx, tid, adtier.GoogleImages) {
				l := adtier.LockOf(adtier.GoogleImages)
				httpapi.Error(w, http.StatusPaymentRequired, "plan_required", l.Label+" comes with the "+l.Plan+" plan", map[string]any{"feature": l.Feature, "plan": l.Plan})
				return
			}
			set[KeyImagesShare] = s
		case "google_recommendations":
			s, _ := v.(string)
			if s != RecModeAuto && s != RecModeApprove {
				httpapi.Error(w, http.StatusBadRequest, "invalid_value", "google_recommendations is auto or approve", nil)
				return
			}
			set[KeyRecMode] = s
		case "google_first", "google_first_all_pictures", "auto_setup":
			b, isBool := v.(bool)
			if !isBool {
				httpapi.Error(w, http.StatusBadRequest, "invalid_value", name+" is true or false", nil)
				return
			}
			set[freeSwitches[name]] = map[bool]string{true: "on", false: "off"}[b]
		default:
			key, ok := prefSwitches[name]
			b, isBool := v.(bool)
			if !ok || !isBool {
				httpapi.Error(w, http.StatusBadRequest, "invalid_value", name+" is not a setting here", nil)
				return
			}
			set[key] = map[bool]string{true: "on", false: "off"}[b]
		}
	}
	for k, v := range set {
		if err := svcconfig.SetTenant(ctx, h.DB, tid, k, v, "Set by the business in Settings, Ads setup"); err != nil {
			h.fail(w, err)
			return
		}
	}
	if set[KeyAutoFix] == "on" {
		if err := h.setupNow(ctx, tid); err != nil {
			h.Logger.Warn("ads set-up: accounts not brought forward", zap.String("tenant", tid.String()), zap.Error(err))
		}
	}
	httpapi.JSON(w, http.StatusOK, h.preferences(ctx, tid))
}

// LibraryUsage handles GET /api/v1/library/usage: the business's kept files (Brand images plus
// approved Studio videos and posters), their space and today's uploads against its plan (-1: no
// limit), with the next plan up.
// @Summary Kept files, space and uploads today against the plan
// @Tags Media
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} library.Usage
// @Security bearerAuth
// @Router /library/usage [get]
func LibraryUsage(g *library.Guard) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tid, ok := tenantOf(w, r)
		if !ok {
			return
		}
		u, err := g.UsageOf(r.Context(), tid)
		if err != nil {
			httpapi.Error(w, http.StatusInternalServerError, "internal", "usage could not be read", nil)
			return
		}
		httpapi.JSON(w, http.StatusOK, u)
	}
}
