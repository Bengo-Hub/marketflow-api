package adsetup

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
)

// The setup list of one Google campaign (growth plan Phase 1): the lead page or funnel, the
// booking link, the lead form, conversions, the logo and the privacy link. Each item is done, or
// says what is missing with a link to the exact page in MarketFlow or Google Ads. It only reads.

// campaignSetupIn is what the list is built from.
type campaignSetupIn struct {
	Slug, CustomerID string
	// Campaign is this campaign's page in MarketFlow (its improvements are the in-app fixes).
	Campaign string
	// LeadPage is where the business's ad clicks should go ("" when it has none).
	LeadPage string
	// GroupURLs are the asset groups' final URLs; AssetURLs those of their assets.
	GroupURLs, AssetURLs []string
	// BookingURL is the business's booking page ("" when booking or its sitelink is off).
	BookingURL string
	Sitelinks  []string
	// LeadForm is nil when Google did not answer.
	LeadForm *bool
	// LeadAction is the conversion action MarketFlow's leads are sent to ("" none).
	LeadAction string
	// Logos is nil when Google did not answer.
	Logos   *int
	Privacy string
	Cfg     Config
}

// campaignSetup builds the list.
func campaignSetup(in campaignSetupIn) []Item {
	page := func(path, label string) *Link { return &Link{Label: label, URL: "/" + in.Slug + path} }
	item := func(key, title string, done bool, detail string, l *Link) Item {
		it := Item{Key: key, Title: title, Status: StatusOK, Detail: detail}
		if !done {
			it.Status, it.Link = StatusAction, l
		}
		return it
	}
	var out []Item

	links := append(append([]string{}, in.GroupURLs...), in.AssetURLs...)
	switch {
	case in.LeadPage == "":
		out = append(out, item("campaign.lead_page", "Lead page or funnel", false,
			"No lead page about what this campaign sells is published yet, so clicks go to the website.", page("/funnels", "Publish a lead page")))
	case anySamePage(links, in.LeadPage):
		out = append(out, item("campaign.lead_page", "Lead page or funnel", true, "Clicks go to "+in.LeadPage+".", nil))
	case len(links) == 0:
		out = append(out, item("campaign.lead_page", "Lead page or funnel", false,
			"Google shows no link on this campaign's ad groups, so clicks go to your Google Business Profile and not to "+in.LeadPage+". The way to change it is in this campaign's improvements.",
			&Link{Label: "See the improvements", URL: in.Campaign + "#improvements"}))
	default:
		out = append(out, item("campaign.lead_page", "Lead page or funnel", false,
			"Clicks go to "+links[0]+", not the lead page "+in.LeadPage+". MarketFlow offers the switch in this campaign's improvements.", &Link{Label: "See the improvements", URL: in.Campaign + "#improvements"}))
	}

	if in.BookingURL == "" {
		out = append(out, Item{Key: "campaign.booking", Title: "Booking link", Status: StatusInfo, Detail: "Booking is off for this business."})
	} else {
		out = append(out, item("campaign.booking", "Booking link", anySamePage(in.Sitelinks, in.BookingURL),
			"A \"Book a call\" sitelink to "+in.BookingURL+".", in.Cfg.link("google_assets", "Add the sitelink in Google Ads", in.CustomerID)))
	}

	switch {
	case in.LeadForm == nil:
		out = append(out, Item{Key: "campaign.lead_form", Title: "Lead form", Status: StatusUnknown, Detail: "Google did not answer; try again shortly."})
	default:
		out = append(out, item("campaign.lead_form", "Lead form", *in.LeadForm, "People can send their name, email and phone without leaving the ad.",
			&Link{Label: "Add the lead form", URL: in.Campaign + "#improvements"}))
	}

	out = append(out, item("campaign.conversions", "Conversions", in.LeadAction != "",
		"MarketFlow's leads are sent to Google as conversions, so it finds more people like them.", page("/settings/integrations", "Map Lead to a conversion action")))

	switch {
	case in.Logos == nil:
		out = append(out, Item{Key: "campaign.logo", Title: "Logo", Status: StatusUnknown, Detail: "Google did not answer; try again shortly."})
	default:
		out = append(out, item("campaign.logo", "Logo", *in.Logos > 0, "Google shows the business's logo with the ads.", page("/settings/profile", "Add your logo")))
	}

	out = append(out, item("campaign.privacy", "Privacy link", in.Privacy != "",
		"Google needs a privacy policy link for a lead form.", page("/settings/profile", "Add your privacy policy link")))
	return out
}

// anySamePage reports whether one of links opens page (host and path, without the query).
func anySamePage(links []string, page string) bool {
	p, err := url.Parse(strings.TrimSpace(page))
	if err != nil || p.Host == "" {
		return false
	}
	for _, l := range links {
		u, err := url.Parse(strings.TrimSpace(l))
		if err == nil && strings.EqualFold(strings.TrimPrefix(u.Host, "www."), strings.TrimPrefix(p.Host, "www.")) &&
			strings.TrimRight(u.Path, "/") == strings.TrimRight(p.Path, "/") {
			return true
		}
	}
	return false
}

// GoogleCampaignSetup handles GET /api/v1/ads-setup/google/campaign-setup?account_id=&campaign_id=:
// the campaign's setup list, read only.
// @Summary A Google campaign's setup list: lead page, booking link, lead form, conversions, logo, privacy link
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param account_id query string true "Connected Google Ads account id"
// @Param campaign_id query string true "Google campaign id"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads-setup/google/campaign-setup [get]
func (h *Handler) GoogleCampaignSetup(w http.ResponseWriter, r *http.Request) {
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
	t, err := h.DB.Tenant.Get(ctx, tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	ads, err := h.googleAds(ctx, a)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "reconnect", "connect the Google Ads account again in Settings, Integrations", nil)
		return
	}
	in := h.campaignSetupInput(ctx, ads, a, t, camp)
	httpapi.JSON(w, http.StatusOK, map[string]any{"campaign_id": camp, "items": campaignSetup(in)})
}

// campaignSetupInput reads what the list needs; a read Google does not answer leaves its item unknown.
func (h *Handler) campaignSetupInput(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, camp string) campaignSetupIn {
	in := campaignSetupIn{Slug: t.Slug, CustomerID: a.ExternalID, Campaign: "/" + t.Slug + "/campaigns/live/google/" + a.ID.String() + "/" + camp,
		LeadAction: googleads.MappingOf(a)["Lead"],
		Privacy:    creative.TenantPrivacyURL(t), Cfg: LoadConfig(ctx, h.DB, t.ID)}
	if h.Auto != nil {
		if creative.BookingOpen(t) && creative.BookingSitelinkOn(ctx, h.DB, t) && h.Auto.Portal != "" {
			in.BookingURL = strings.TrimRight(h.Auto.Portal, "/") + "/book/" + t.Slug
		}
	}
	var names []string
	if l, err := ads.CampaignLinks(ctx, a.ExternalID, camp); err == nil {
		names = append(names, l.Name)
		for _, g := range l.Groups {
			in.GroupURLs = append(in.GroupURLs, g.FinalURLs...)
			names = append(names, g.Name)
		}
		for _, x := range l.Assets {
			in.AssetURLs = append(in.AssetURLs, x.FinalURLs...)
		}
	}
	if h.Auto != nil {
		// A campaign that already opens one of the business's own pages is right as it is.
		if in.LeadPage = h.Auto.ownPage(in.GroupURLs); in.LeadPage == "" {
			in.LeadPage = h.Auto.campaignPageOf(ctx, t)(camp, subject(in.GroupURLs, names...))
		}
	}
	if s, err := ads.CampaignSetupAssets(ctx, a.ExternalID, camp); err == nil {
		n := s.Logos
		in.Logos, in.Sitelinks = &n, s.Sitelinks
	}
	if has, err := ads.HasCampaignLeadForm(ctx, a.ExternalID, camp); err == nil {
		in.LeadForm = &has
	}
	return in
}
