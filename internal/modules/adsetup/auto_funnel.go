package adsetup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/funnels"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
	"github.com/bengobox/marketflow-api/internal/platform/adlinks"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// A lead page for a campaign that was made on Google itself (owner, 2026-12-28: a running campaign
// had no page that asks for a name and a phone number). MarketFlow makes one from the business's own
// offerings that the campaign's texts name: a headline, those offerings with their descriptions, and
// a form whose leads arrive in MarketFlow. It costs nothing and is made once per campaign: a page the
// owner takes away stays away. Pointing the ads at it is a separate change (leadPageFor), and for a
// campaign that opens the Business Profile the owner approves it (ReplaceGroup) or presses "Make and
// link a lead page" (LinkLeadPage).

// KindLeadFunnel is a lead page made for one campaign.
const KindLeadFunnel = "google_lead_funnel"

// KeyAutoFunnels switches the pages off (on by default; platform row, tenant row over it).
const KeyAutoFunnels = "ads.auto_optimise.lead_funnels"

const (
	pageOffers = 6 // at most this many offerings on one page
	pagePoint  = "Page: "
)

// FunnelMaker makes and archives lead pages (funnels.Service).
type FunnelMaker interface {
	CreateForCampaign(ctx context.Context, in funnels.CampaignFunnelInput) (funnels.AdFunnel, error)
	Delete(ctx context.Context, tenantID, funnelID uuid.UUID) error
}

var (
	errNoOffering = errors.New("MarketFlow cannot tell which of your products this campaign sells. Add them in Settings, Public profile, or publish a lead page about it in Funnels")
	errPageInUse  = fmt.Errorf("%w: your ads open this page, so first undo the change that sends them there", errNotNow)
)

// campaignPage is the published lead page made for one Google campaign, "" when there is none.
func (o *AutoOptimiser) campaignPage(ctx context.Context, t *ent.Tenant, campaignID string) string {
	portal := strings.TrimRight(o.Portal, "/")
	if portal == "" || campaignID == "" {
		return ""
	}
	f, err := o.H.DB.Funnel.Query().
		Where(funnel.TenantID(t.ID), funnel.StatusEQ("published"), func(s *entsql.Selector) {
			s.Where(sqljson.ValueEQ(funnel.FieldMetadata, "google:"+campaignID, sqljson.Path(funnels.MetaAdCampaign)))
		}).
		Order(ent.Desc(funnel.FieldUpdatedAt)).First(ctx)
	if err != nil || f.Slug == "" {
		return ""
	}
	return portal + "/f/" + url.PathEscape(f.Slug)
}

// ownerPage reports that the business named one page for all its ads (ads.lead_page_url).
func (o *AutoOptimiser) ownerPage(ctx context.Context, t *ent.Tenant) bool {
	return httpsURL(strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, t.ID, KeyLeadPageURL)))
}

// campaignPageOf tells where the clicks of one campaign go: the page the business named, else the
// page made for this campaign, else its lead page about the same thing (leadPageOf).
func (o *AutoOptimiser) campaignPageOf(ctx context.Context, t *ent.Tenant) func(campaignID, about string) string {
	general := o.leadPageOf(ctx, t)
	if o.ownerPage(ctx, t) {
		return func(_, about string) string { return general(about) }
	}
	own := map[string]string{}
	return func(campaignID, about string) string {
		p, asked := own[campaignID]
		if !asked {
			p = o.campaignPage(ctx, t, campaignID)
			own[campaignID] = p
		}
		return firstNonEmptyS(p, general(about))
	}
}

// leadFunnels makes the lead page of each running campaign that has none. only names one campaign.
func (o *AutoOptimiser) leadFunnels(ctx context.Context, a *ent.ConnectedAccount, t *ent.Tenant, groups []google.AssetGroup, urls map[string][]string, only string) error {
	if o.Funnels == nil || o.Portal == "" || !on(ctx, o.H.DB, t.ID, KeyAutoFunnels) || o.ownerPage(ctx, t) ||
		creative.Destination(ctx, o.H.DB, t) != creative.DestFunnel {
		return nil
	}
	byCampaign, order := map[string][]google.AssetGroup{}, []string{}
	for _, g := range groups {
		if g.CampaignID == "" || (only != "" && g.CampaignID != only) {
			continue
		}
		if byCampaign[g.CampaignID] == nil {
			order = append(order, g.CampaignID)
		}
		byCampaign[g.CampaignID] = append(byCampaign[g.CampaignID], g)
	}
	var general func(string) string
	var errs []error
	for _, id := range order {
		list := byCampaign[id]
		// A campaign that opens a page somebody chose keeps it, and one whose links Google did not
		// tell is left for the next run.
		if slices.ContainsFunc(list, func(g google.AssetGroup) bool {
			have, read := urls[g.ID]
			return !read || (len(have) > 0 && !homePage(have[0]))
		}) {
			continue
		}
		if o.settled(ctx, a, KindLeadFunnel+":"+id) || o.campaignPage(ctx, t, id) != "" {
			continue
		}
		if !actionlink.Forever(t) {
			// Anyone else may have published a page about it already. A distributor's own page shows
			// their whole range, so a campaign of theirs still gets its own.
			if general == nil {
				general = o.leadPageOf(ctx, t)
			}
			if general(campaignSubject(list, urls)) != "" {
				continue
			}
		}
		if _, err := o.makePage(ctx, a, t, id, list); err != nil && !errors.Is(err, errNoOffering) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// campaignSubject is what a campaign's asset groups advertise together.
func campaignSubject(groups []google.AssetGroup, urls map[string][]string) string {
	var out []string
	for _, g := range groups {
		out = append(out, groupSubject(g, urls[g.ID]))
	}
	return strings.Join(out, " ")
}

// makePage makes and logs the lead page of one campaign and answers its address.
func (o *AutoOptimiser) makePage(ctx context.Context, a *ent.ConnectedAccount, t *ent.Tenant, campaignID string, groups []google.AssetGroup) (string, error) {
	name := groups[0].CampaignName
	texts := []string{name}
	for _, g := range groups {
		texts = append(texts, g.Name)
		for s := range g.Texts {
			texts = append(texts, s)
		}
	}
	in, ok := pageContent(t.Name, loadProfile(ctx, t, nil, nil), texts, o.Portal)
	if !ok {
		return "", errNoOffering
	}
	in.TenantID, in.Platform, in.CampaignID, in.Campaign = t.ID, "google", campaignID, name
	c := Change{CampaignID: campaignID, CampaignName: name, Kind: KindLeadFunnel, Key: KindLeadFunnel + ":" + campaignID,
		Title: "Made a lead page for \"" + firstNonEmptyS(name, "this campaign") + "\""}
	f, err := o.Funnels.CreateForCampaign(ctx, in)
	if err != nil {
		// Our own database, not Google: "no answer" lets the next run try again (passingFault).
		c.Status, c.Error = ChangeFailed, "The page was not saved (no answer from the database): "+safeErr(err)
		o.log(ctx, a, c)
		return "", err
	}
	page := strings.TrimRight(o.Portal, "/") + "/f/" + url.PathEscape(f.Slug)
	c.Status, c.Undo = ChangeApplied, map[string]any{"funnel_id": f.ID.String()}
	c.Points = []string{in.Headline, pagePoint + page, "Asks for a name, a phone number and an email; leads arrive in MarketFlow"}
	o.log(ctx, a, c)
	return page, nil
}

// pageContent is the words and the picture of a campaign's lead page, from the offerings its texts
// name. false when they name none: a page about the wrong thing is worse than no page.
func pageContent(business string, p Profile, texts []string, portal string) (funnels.CampaignFunnelInput, bool) {
	offers := namedOffers(business, p.Offers, texts)
	if len(offers) == 0 {
		return funnels.CampaignFunnelInput{}, false
	}
	in := funnels.CampaignFunnelInput{Headline: offers[0].Name, Subheadline: "Leave your name, phone number and email. " + business + " replies with the price and how to order."}
	for _, f := range offers {
		if in.ImageURL = pictureURL(f.ImageURL, portal); in.ImageURL != "" {
			break
		}
	}
	if len(offers) == 1 {
		in.Description = offers[0].Description
		return in, true
	}
	top := make([]string, 0, 3)
	for _, f := range offers[:min(3, len(offers))] {
		top = append(top, f.Name)
	}
	in.Headline = strings.Join(top[:len(top)-1], ", ") + " and " + top[len(top)-1]
	lines := make([]string, 0, len(offers))
	for _, f := range offers {
		if f.Description != "" {
			lines = append(lines, "- "+f.Name+": "+f.Description)
		} else {
			lines = append(lines, "- "+f.Name)
		}
	}
	in.Description = strings.Join(lines, "\n")
	return in, true
}

// namedOffers are the offerings the texts name, the most often named first, at most pageOffers. An
// offering counts when a text holds its whole name; only when no text holds one does a text about it
// count, because "aloe vera toothgel" is not about every product with aloe vera in it.
func namedOffers(business string, offers []ProfileOffer, texts []string) []ProfileOffer {
	low := make([]string, len(texts))
	for i, s := range texts {
		low[i] = " " + plainWords(s) + " "
	}
	count := func(names func(f ProfileOffer, i int) bool) []ProfileOffer {
		hits := map[string]int{}
		var out []ProfileOffer
		for _, f := range offers {
			for i := range texts {
				if names(f, i) {
					hits[f.Name]++
				}
			}
			if hits[f.Name] > 0 {
				out = append(out, f)
			}
		}
		slices.SortStableFunc(out, func(x, y ProfileOffer) int { return hits[y.Name] - hits[x.Name] })
		return out[:min(len(out), pageOffers)]
	}
	if out := count(func(f ProfileOffer, i int) bool {
		n := plainWords(f.Name)
		return n != "" && strings.Contains(low[i], " "+n+" ")
	}); len(out) > 0 {
		return out
	}
	return count(func(f ProfileOffer, i int) bool { return searchthemes.About(f.Name, texts[i], business) })
}

// plainWords is a text in lower case with one space between its words and no signs.
func plainWords(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r < 128
	}), " ")
}

// pictureURL is an offering's picture as a full https address ("" when it is none). The shared
// Forever pictures are kept as paths on the portal.
func pictureURL(raw, portal string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		raw = strings.TrimRight(portal, "/") + raw
	}
	if !httpsURL(raw) {
		return ""
	}
	return raw
}

// undoFunnel archives a page MarketFlow made. A page the ads open now stays: they would lead nowhere.
func (o *AutoOptimiser) undoFunnel(ctx context.Context, a *ent.ConnectedAccount, c Change) (Change, error) {
	raw, _ := c.Undo["funnel_id"].(string)
	id, err := uuid.Parse(raw)
	if c.Status != ChangeApplied || err != nil || o.Funnels == nil {
		return c, errNotNow
	}
	page := pageOf(c)
	rows, err := o.leadPageRows(ctx, a)
	if err != nil {
		return c, fmt.Errorf("%w: %v", errNotSaved, err)
	}
	for _, r := range rows {
		if x := changeOf(r); x.Status == ChangeApplied && slices.Contains(strsOf(x.Undo["urls_new"]), page) {
			return c, errPageInUse
		}
	}
	if err := o.Funnels.Delete(ctx, a.TenantID, id); err != nil {
		return c, fmt.Errorf("%w: %v", errNotSaved, err)
	}
	c.Status = ChangeUndone
	c.Points = append(c.Points, "undo on "+o.now().UTC().Format("2 Jan 2006 15:04")+" UTC")
	return c, nil
}

// leadPageRows are the account's lead page records (where its asset groups send people), newest first.
func (o *AutoOptimiser) leadPageRows(ctx context.Context, a *ent.ConnectedAccount) ([]*ent.AuditLog, error) {
	return o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("kind", KindLeadPage)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(100).All(ctx)
}

// pageOf is the address of the page a KindLeadFunnel change made.
func pageOf(c Change) string {
	for _, p := range c.Points {
		if s, ok := strings.CutPrefix(p, pagePoint); ok {
			return s
		}
	}
	return ""
}

// funnelLinks open the page and the asset groups that should send people there.
func funnelLinks(c Change, customerID string) []Link {
	var out []Link
	if p := pageOf(c); p != "" {
		out = append(out, Link{Label: "Open the page", URL: p})
	}
	if c.CampaignID != "" {
		out = append(out, Link{Label: "Asset groups", URL: adlinks.GoogleAssetGroups(customerID, c.CampaignID)})
	}
	return out
}

// LinkLeadPage makes the campaign's lead page when it has none and sends its ads there now: the
// owner's own press, so it waits for no clicks and needs no second approval. An asset group with a
// link gets the new one; a group that opens the Business Profile, where Google takes no link, gets a
// new asset group beside it that opens the page (ReplaceGroup). Every part is logged with its Undo.
// It answers the page and how many asset groups open it now, with Google's reason for the rest.
func (o *AutoOptimiser) LinkLeadPage(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, campaignID string) (page string, linked int, refused []string, err error) {
	ctx = WithOwnerRetry(ctx)
	switch creative.Destination(ctx, o.H.DB, t) {
	case creative.DestBooking:
		return "", 0, nil, fmt.Errorf("%w: your ads are set to open your booking page, so first set them to open lead pages", errNotNow)
	case creative.DestWebsite:
		return "", 0, nil, fmt.Errorf("%w: your ads are set to open your website, so first set them to open lead pages", errNotNow)
	}
	states, err := ads.CampaignGroups(ctx, a.ExternalID, campaignID)
	if err != nil {
		return "", 0, nil, err
	}
	running, err := ads.ForCampaign(campaignID).AssetGroups(ctx, a.ExternalID)
	if err != nil {
		return "", 0, nil, err
	}
	full := map[string]google.AssetGroup{}
	name := ""
	for _, g := range running {
		if g.CampaignID == campaignID {
			full[g.ID], name = g, g.CampaignName
		}
	}
	urls := map[string][]string{}
	var groups []google.AssetGroup
	for _, s := range states {
		if st, _, _ := strings.Cut(s.Status, "/"); st != "ENABLED" {
			continue
		}
		g, ok := full[s.ID]
		if !ok {
			g = google.AssetGroup{ID: s.ID, Name: s.Name, CampaignID: campaignID, CampaignName: name, Texts: map[string]bool{}}
		}
		groups, urls[s.ID] = append(groups, g), s.FinalURLs
	}
	if len(groups) == 0 {
		return "", 0, nil, fmt.Errorf("%w: the campaign has no asset group that is switched on", errNotNow)
	}
	if o.ownerPage(ctx, t) {
		page = o.leadPageOf(ctx, t)("")
	} else if page = o.campaignPage(ctx, t, campaignID); page == "" {
		if !actionlink.Forever(t) {
			page = o.leadPageOf(ctx, t)(campaignSubject(groups, urls))
		}
		if page == "" {
			if o.Funnels == nil || o.Portal == "" {
				return "", 0, nil, errNotNow
			}
			if page, err = o.makePage(ctx, a, t, campaignID, groups); err != nil {
				return "", 0, nil, err
			}
		}
	}
	for _, g := range groups {
		have := urls[g.ID]
		switch {
		case len(have) > 0 && strings.EqualFold(have[0], page):
			linked++
		case len(have) > 0:
			if err := o.leadPageFor(ctx, ads, a, g, have, page, true, true); err != nil {
				refused = append(refused, g.Name+": "+safeErr(err))
			} else {
				linked++
			}
		default:
			why, err := o.replaceFor(ctx, ads, a, g, page)
			if err != nil {
				return page, linked, refused, err
			}
			if why != "" {
				refused = append(refused, g.Name+": "+why)
			} else {
				linked++
			}
		}
	}
	if linked > 0 {
		// The campaign opens a page on this address now, so the business's other pages can stand
		// under the ads (Google takes only links on the address the ads open).
		if err := o.sitelinks(ctx, ads, a, t, groups, loadProfile(ctx, t, o.H.facts(t.ID), nil)); err != nil {
			o.Logger.Warn("auto-optimiser: sitelinks after a new lead page", zap.Error(err))
		}
	}
	return page, linked, refused, nil
}

// replaceFor makes the asset group that opens page beside one that opens the Business Profile, on
// the group's own record. It answers Google's reason when Google refused it.
func (o *AutoOptimiser) replaceFor(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, g google.AssetGroup, page string) (string, error) {
	o.profileStep(ctx, a, g, page)
	rows, err := o.leadPageRows(ctx, a)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errNotSaved, err)
	}
	i := slices.IndexFunc(rows, func(r *ent.AuditLog) bool { return groupOf(changeOf(r)) == g.ID })
	if i < 0 {
		return "", errNotSaved
	}
	row := rows[i]
	c := changeOf(row)
	if c.Status == ChangeApplied && c.Undo["new_group"] != nil {
		return "", nil // made earlier: the old group is paused once Google shows the new one as Eligible
	}
	// The owner asks for it now, whatever they did with the step before.
	step := profileStepOf(g, page)
	step.Attempts = c.Attempts
	if c, err = o.ReplaceGroup(ctx, ads, a, step); err != nil {
		return "", err
	}
	c.Platform, c.AccountID, c.By = platformOf[a.AccountType], a.ID.String(), "MarketFlow"
	if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
		return "", fmt.Errorf("%w: %v", errNotSaved, err)
	}
	if c.Status != ChangeApplied {
		return c.Error, nil
	}
	return "", nil
}

// CampaignLeadPage handles POST /api/v1/ads-setup/{id}/campaigns/{campaign}/lead-page: makes the
// campaign's lead page and sends its ads there (the approving roles).
// @Summary Make a Google campaign's lead page and send its ads there
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Connected Google Ads account id"
// @Param campaign path string true "Google campaign id"
// @Success 200 {object} LeadPageAnswer
// @Success 202 {object} LeadPageAnswer
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads-setup/{id}/campaigns/{campaign}/lead-page [post]
func (h *Handler) CampaignLeadPage(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) || h.Auto == nil {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	camp := chi.URLParam(r, "campaign")
	if !digitsOnly(camp) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_campaign", "invalid campaign id", nil)
		return
	}
	_, a, ok := h.load(w, r)
	if !ok {
		return
	}
	t, err := h.DB.Tenant.Get(r.Context(), tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	if a.AccountType != typeGoogle {
		httpapi.Error(w, http.StatusBadRequest, "google_only", "lead pages are linked this way on Google Ads campaigns", nil)
		return
	}
	if !h.Gate.Has(r.Context(), tid, adtier.AutoOptimise) {
		l := adtier.LockOf(adtier.AutoOptimise)
		httpapi.Error(w, http.StatusPaymentRequired, "plan_required", l.Label+" comes with the "+l.Plan+" plan", map[string]any{"feature": l.Feature, "plan": l.Plan})
		return
	}
	ads, err := h.googleAds(r.Context(), a)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "reconnect", "connect the Google Ads account again in Settings, Integrations", nil)
		return
	}
	// Two presses at once would make two asset groups.
	if !sharedcache.ClaimPeriod(r.Context(), "mf:ads-lead-page:"+a.ID.String()+":"+camp, time.Minute) {
		httpapi.Error(w, http.StatusTooManyRequests, "too_soon", "this is being done now; look again in a minute", nil)
		return
	}
	out, finished, err := inTime(h, w, r, a, "campaign lead page", func(ctx context.Context) (LeadPageAnswer, error) {
		var out LeadPageAnswer
		var err error
		out.Page, out.Linked, out.Refused, err = h.Auto.LinkLeadPage(ctx, ads, a, t, camp)
		if err != nil && !errors.Is(err, errNotNow) && !errors.Is(err, errNoOffering) {
			h.Logger.Warn("campaign lead page", zap.String("campaign", camp), zap.Error(err))
		}
		return out, err
	})
	switch {
	case !finished:
		httpapi.JSON(w, http.StatusAccepted, LeadPageAnswer{Working: true})
		return
	case errors.Is(err, errBusy):
		httpapi.Error(w, http.StatusConflict, "still_working", err.Error(), nil)
		return
	case errors.Is(err, errNoOffering):
		httpapi.Error(w, http.StatusConflict, "no_offering", err.Error(), nil)
		return
	case errors.Is(err, errNotNow):
		httpapi.Error(w, http.StatusConflict, "not_now", err.Error(), nil)
		return
	case errors.Is(err, errNotSaved):
		h.fail(w, err)
		return
	case err != nil:
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "Google Ads did not accept it: "+safeErr(err), nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// LeadPageAnswer is what "Make and link a lead page" did: the page, how many asset groups open it
// and Google's reason for the rest.
type LeadPageAnswer struct {
	Page    string   `json:"page"`
	Linked  int      `json:"linked"`
	Refused []string `json:"refused"`
	// Working: Google takes longer than the page can wait, so the work goes on by itself.
	Working bool `json:"working,omitempty"`
}
