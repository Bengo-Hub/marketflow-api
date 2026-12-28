package adsetup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"go.uber.org/zap"
)

// Lead-ready Google campaigns (owner, 2026-11-30, from "Codevertex Software Campaign": 122 clicks,
// no lead, tracking set up correctly). Four free changes, each logged with Undo, for every tenant:
//  1. the asset groups' final URL moves from the website's home page to a MarketFlow lead page (the
//     tenant's ads.lead_page_url, else the page made for this campaign (auto_funnel.go), else a
//     Forever distributor's own page, else its newest published lead page about what the campaign
//     sells), and Google's final URL
//     expansion is turned off so clicks reach that page. Applied on its own once a campaign has had
//     ads.auto_optimise.lead_page_min_clicks clicks (default 100) in 30 days with no conversion;
//     before that it waits for the owner's approval;
//  2. new leads and booked meetings are reported to Google as their own conversions next to the
//     qualified lead (MarketFlow's "Send leads back" mapping; the conversion actions are made when
//     missing);
//  3. a Google lead form asset (name, email, phone) joins each campaign that has none, when the
//     business has its own privacy policy link; its leads come to MarketFlow by webhook;
//  4. low-quality placements are excluded for the whole account (ads.auto_optimise.google_exclusions,
//     default every mobile app, category 69500).

// Change kinds of the lead-ready fixes.
const (
	KindLeadPage    = "google_lead_page"
	KindLeadForm    = "google_lead_form"
	KindExclusions  = "google_exclusions"
	KindConversions = "google_conversions"
)

// Config keys of the lead-ready fixes.
const (
	KeyAutoLeadReady    = "ads.auto_optimise.google_lead_ready"    // on (default) or off
	KeyLeadPageURL      = "ads.lead_page_url"                      // tenant: where ad clicks go
	KeyLeadPageClicks   = "ads.auto_optimise.lead_page_min_clicks" // default 100
	KeyExclusions       = "ads.auto_optimise.google_exclusions"    // "app:69500,placement:example.com"
	metaLeadFormKey     = "lead_form_secret"                       // connected account metadata
	metaLeadFormPrivacy = "lead_form_privacy_url"                  // connected account metadata: the privacy link an approved run passed
	urlExpansionType    = "FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION"
)

// Conversion action names the optimiser makes when a tenant has none for the event.
var conversionNames = map[string][2]string{
	"NewLead": {"MarketFlow new lead", "SUBMIT_LEAD_FORM"},
	"Booking": {"MarketFlow booked meeting", "BOOK_APPOINTMENT"},
}

// LeadReadyOptions are the owner's choices for one run (the internal route); zero runs the rules.
type LeadReadyOptions struct {
	CampaignID string
	// Approved applies the lead page now, without waiting for the clicks threshold.
	Approved bool
	// LeadPageURL overrides the tenant's lead page for this run.
	LeadPageURL string
	// PrivacyURL is the business's privacy policy for the lead form when its profile has none.
	PrivacyURL string
}

// leadReady runs the four fixes on one account.
func (o *AutoOptimiser) leadReady(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, opt LeadReadyOptions) error {
	if opt.Approved {
		ctx = WithOwnerRetry(ctx) // an owner-approved run tries refused changes again (the lead form too)
	}
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, safeErr(err))
		}
	}
	note(o.conversions(ctx, ads, a))
	note(o.exclusions(ctx, ads, a, opt.Approved))
	results, err := ads.CampaignResults(ctx, a.ExternalID, "LAST_30_DAYS")
	note(err)
	groups, err := ads.AssetGroups(ctx, a.ExternalID)
	note(err)
	urls, err := ads.GroupFinalURLs(ctx, a.ExternalID)
	note(err)
	if opt.CampaignID != "" && opt.Approved {
		// An approved run on one campaign takes its asset groups whatever their serving state (a
		// campaign that is not serving is the one that needs the fix).
		if list, err := ads.CampaignGroups(ctx, a.ExternalID, opt.CampaignID); err == nil {
			known := map[string]bool{}
			for _, g := range groups {
				known[g.ID] = true
			}
			if urls == nil {
				urls = map[string][]string{}
			}
			for _, s := range list {
				if !known[s.ID] {
					groups = append(groups, google.AssetGroup{ID: s.ID, Name: s.Name, CampaignID: opt.CampaignID,
						Count: map[string]int{}, Texts: map[string]bool{}, Videos: map[string]bool{}, Names: map[string]bool{}})
				}
				urls[s.ID] = s.FinalURLs
			}
		} else {
			note(err)
		}
	}
	named := strings.TrimSpace(opt.LeadPageURL)
	if named == "" {
		note(o.leadFunnels(ctx, a, t, groups, urls, opt.CampaignID)) // auto_funnel.go
	}
	pageFor := o.campaignPageOf(ctx, t)
	if named != "" {
		pageFor = func(_, _ string) string { return named }
	}
	minClicks := int64(100)
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, a.TenantID, KeyLeadPageClicks))); err == nil && n >= 0 {
		minClicks = int64(n)
	}
	stats := map[string]google.CampaignResult{}
	for _, r := range results {
		stats[r.ID] = r
	}
	formDone := map[string]bool{}
	for _, g := range groups {
		if opt.CampaignID != "" && g.CampaignID != opt.CampaignID {
			continue
		}
		res := stats[g.CampaignID]
		if g.CampaignName == "" {
			g.CampaignName = res.Name
		}
		ready := opt.Approved || (res.Clicks >= minClicks && res.Conversions == 0)
		have, read := urls[g.ID]
		if page := pageFor(g.CampaignID, groupSubject(g, have)); page != "" {
			explicit := opt.Approved && opt.LeadPageURL != ""
			if read && len(have) == 0 && !explicit {
				o.profileStep(ctx, a, g, page)
			} else {
				note(o.leadPageFor(ctx, ads, a, g, have, page, ready, explicit))
			}
		}
		if !formDone[g.CampaignID] {
			formDone[g.CampaignID] = true
			note(o.leadForm(ctx, ads, a, t, g, opt.PrivacyURL))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// leadPageOf tells where the clicks of a campaign about something go: the tenant's own setting,
// else its one page for everything (LeadPage), else its newest published lead page about the same
// thing, "" when it has none. The pages are read once, on the first question that needs them.
func (o *AutoOptimiser) leadPageOf(ctx context.Context, t *ent.Tenant) func(about string) string {
	one := strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, t.ID, KeyLeadPageURL))
	if !httpsURL(one) {
		one = ""
		if o.LeadPage != nil {
			one = o.LeadPage(ctx, t)
		}
	}
	if one != "" {
		return func(string) string { return one }
	}
	pages := sync.OnceValue(func() []publishedPage { return o.publishedPages(ctx, t) })
	return func(about string) string {
		if strings.TrimSpace(about) == "" {
			return ""
		}
		for _, p := range pages() {
			if fits(t, p.about(), about) {
				return p.URL
			}
		}
		return ""
	}
}

// homePage reports a URL that is a site's home page (no path beyond "/").
func homePage(u string) bool {
	p, err := url.Parse(strings.TrimSpace(u))
	if err != nil || p.Host == "" {
		return false
	}
	return strings.Trim(p.Path, "/") == "" && p.RawQuery == ""
}

// leadPageFor moves one asset group from the home page to the lead page and turns off final URL
// expansion on its campaign. A campaign not ready yet gets an approval item instead.
// explicit is an owner-approved run naming the page: it replaces any final URL, once per page.
func (o *AutoOptimiser) leadPageFor(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, g google.AssetGroup, have []string, page string, ready, explicit bool) error {
	if len(have) > 0 && strings.EqualFold(have[0], page) {
		return o.expansionOff(ctx, ads, a, g.CampaignID, g.CampaignName) // approved earlier: finish the change
	}
	if !explicit && (len(have) == 0 || !homePage(have[0])) {
		return nil
	}
	key := KindLeadPage + ":" + g.ID
	if explicit {
		key += ":" + page
	}
	if o.settledExcept(ctx, a, key, explicit || ownerRetry(ctx)) {
		return nil
	}
	c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindLeadPage, Key: key,
		Title:  "Ads in \"" + g.Name + "\" now open your lead page",
		Points: []string{"Was: " + firstNonEmptyS(strings.Join(have, ", "), "no final URL on the asset group"), "Now: " + page}}
	if !ready {
		if o.pending(ctx, a, key) {
			return nil
		}
		c.Status, c.Title = ChangePending, "Send the clicks of \""+g.Name+"\" to your lead page"
		c.Undo = map[string]any{"group_id": g.ID, "urls": have, "urls_new": []string{page}}
		o.log(ctx, a, c)
		return nil
	}
	c.AssetGroupID = g.ID
	if o.profileGroup(ctx, a, g.ID) {
		return nil // the group sends clicks to the Business Profile: a manual step, never retried
	}
	if err := ads.SetGroupFinalURLs(ctx, a.ExternalID, g.ID, []string{page}); err != nil {
		c.Status, c.Error = ChangeFailed, safeErr(err)
		if businessProfileRefusal(c.Error) {
			// Not a failure to retry: only a new asset group in Google Ads gets the lead page.
			c.Status = ChangeManual
			c.Title = "Send the clicks of \"" + g.Name + "\" to your lead page (a step in Google Ads)"
			c.Steps = businessProfileSteps(page, g.Name)
			o.log(ctx, a, c)
			return nil
		}
		o.log(ctx, a, c)
		return err
	}
	c.Status = ChangeApplied
	if len(have) > 0 { // Undo needs the URL it puts back; a group that had none cannot go back to none
		c.Undo = map[string]any{"group_id": g.ID, "urls": have, "urls_new": []string{page}}
	}
	o.log(ctx, a, c)
	return o.expansionOff(ctx, ads, a, g.CampaignID, g.CampaignName)
}

// profileStep tells the owner once that an asset group opens no page of the business: Google leaves
// the final URL out only when the clicks go to the linked Business Profile, and refuses one there.
// The item holds the steps and the approval that makes a new group with the lead page.
func (o *AutoOptimiser) profileStep(ctx context.Context, a *ent.ConnectedAccount, g google.AssetGroup, page string) {
	key := KindLeadPage + ":" + g.ID
	if c, row := o.lastChange(ctx, a, key); row != nil && c.Status == ChangeManual && newPage(c) != page {
		// The step still waits and the campaign has a better page since: it names that one.
		step := profileStepOf(g, page)
		c.Points, c.Steps = step.Points, step.Steps
		if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
			o.Logger.Warn("auto-optimiser: lead page step not updated", zap.Error(err))
		}
		return
	}
	if g.CampaignID == "" || o.settled(ctx, a, key) || o.profileGroup(ctx, a, g.ID) {
		return
	}
	o.log(ctx, a, profileStepOf(g, page))
}

// profileStepOf is that item for one asset group and page.
func profileStepOf(g google.AssetGroup, page string) Change {
	return Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, AssetGroupID: g.ID, Kind: KindLeadPage, Key: KindLeadPage + ":" + g.ID, Status: ChangeManual,
		Title:  "Send the clicks of \"" + g.Name + "\" to your lead page (a step in Google Ads)",
		Points: []string{"Was: no final URL on the asset group", "Now: " + page}, Steps: businessProfileSteps(page, g.Name)}
}

// profileGroup reports an asset group Google already refused a final URL for because it sends
// its clicks to the linked Business Profile (a manual step now, or a refusal logged before the
// manual status existed): MarketFlow never sends that write again.
func (o *AutoOptimiser) profileGroup(ctx context.Context, a *ent.ConnectedAccount, groupID string) bool {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("kind", KindLeadPage)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(100).All(ctx)
	if err != nil {
		return true // unsure: do not send a write Google may refuse again
	}
	for _, r := range rows {
		c := changeOf(r)
		if groupOf(c) != groupID {
			continue
		}
		if c.Status == ChangeManual || businessProfileRefusal(c.Error) || c.Undo["new_group"] != nil {
			return true // a replacement group exists: the old group is left as Google holds it
		}
		for _, x := range c.Attempts {
			if businessProfileRefusal(x.Error) {
				return true
			}
		}
	}
	return false
}

// expansionOff turns off final URL expansion, so Google sends clicks to the lead page only.
func (o *AutoOptimiser) expansionOff(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, campaignID, name string) error {
	key := KindAutomation + ":url_expansion:" + campaignID
	if o.settled(ctx, a, key) {
		return nil
	}
	camps, err := ads.AutomationSettings(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	for _, c := range camps {
		if c.ID != campaignID {
			continue
		}
		next, found := make([]google.AutomationSetting, 0, len(c.Settings)+1), false
		for _, s := range c.Settings {
			if s.Type == urlExpansionType {
				found = true
				if s.Status == "OPTED_OUT" {
					return nil
				}
				s.Status = "OPTED_OUT"
			}
			next = append(next, s)
		}
		if !found {
			next = append(next, google.AutomationSetting{Type: urlExpansionType, Status: "OPTED_OUT"})
		}
		ch := Change{CampaignID: c.ID, CampaignName: firstNonEmptyS(c.Name, name), Kind: KindAutomation, Key: key,
			Title: "Turned off final URL expansion in \"" + firstNonEmptyS(c.Name, name) + "\"", Points: []string{"Clicks go to the page you chose, not other pages of your site"}}
		prev := c.Settings
		if !found {
			prev = append(append([]google.AutomationSetting{}, c.Settings...), google.AutomationSetting{Type: urlExpansionType, Status: "OPTED_IN"})
		}
		if err := ads.SetAutomation(ctx, a.ExternalID, c.ID, next); err != nil {
			ch.Status, ch.Error = ChangeFailed, safeErr(err)
			o.log(ctx, a, ch)
			return err
		}
		ch.Status, ch.Undo = ChangeApplied, map[string]any{"settings": prev}
		o.log(ctx, a, ch)
	}
	return nil
}

func firstNonEmptyS(xs ...string) string {
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}

// leadPrivacy is the policy a lead form shows (owner, 2026-12-06): the business's own link, else the
// one the owner approved for this account, else Codevertex's general policy, the order Meta's forms
// follow (creative.TenantPrivacyURL). general is true for the last one.
func leadPrivacy(t *ent.Tenant, approved string, a *ent.ConnectedAccount) (link string, general bool) {
	own, _ := t.Metadata[creative.PrivacyURLKey].(string)
	kept, _ := a.Metadata[metaLeadFormPrivacy].(string)
	for _, u := range []string{own, approved, kept} {
		if u = strings.TrimSpace(u); httpsURL(u) {
			return u, false
		}
	}
	return creative.TenantPrivacyURL(t), true
}

// leadForm adds a lead form asset to a campaign that has none.
func (o *AutoOptimiser) leadForm(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, g google.AssetGroup, fallback string) error {
	privacy, general := leadPrivacy(t, fallback, a)
	if f := strings.TrimSpace(fallback); f != "" && privacy == f {
		// Kept on the account, so Try again and Check now use the link the owner approved.
		_ = googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaLeadFormPrivacy: privacy})
	}
	if !httpsURL(privacy) || g.CampaignID == "" {
		if g.CampaignID != "" && !o.settled(ctx, a, KindLeadForm+":"+g.CampaignID) && !o.pending(ctx, a, KindLeadForm+":"+g.CampaignID) {
			// Google needs the business's own privacy policy: say so once, on the campaign page.
			o.log(ctx, a, Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindLeadForm, Key: KindLeadForm + ":" + g.CampaignID,
				Status: ChangePending, Title: "Add your privacy policy link to get a Google lead form",
				Points: []string{"Settings, Public profile, Privacy policy link. MarketFlow then adds the form."}})
		}
		return nil
	}
	key := KindLeadForm + ":" + g.CampaignID
	if o.settled(ctx, a, key) {
		return o.nameLeadForm(ctx, ads, a, t, g)
	}
	has, ours := false, false
	if forms, err := ads.CampaignLeadForms(ctx, a.ExternalID, g.CampaignID); err == nil {
		has = len(forms) > 0
		ours = slices.ContainsFunc(forms, func(f google.CampaignLeadForm) bool { return ourForm(a, f) })
	} else if has, err = ads.HasCampaignLeadForm(ctx, a.ExternalID, g.CampaignID); err != nil {
		return err
	}
	// Google asks for its terms at the end of its own form, so an owner who accepted them leaves a
	// form there whose leads stay in Google Ads. MarketFlow's own form then still has to go in.
	last, _ := o.lastChange(ctx, a, key)
	byHand := has && !ours && o.WebhookBase != "" && last.Status == ChangeFailed
	if has && !byHand {
		o.resolve(ctx, a, key, "Google already has a lead form on this campaign")
		return nil
	}
	o.closePending(ctx, a, key) // the "add your privacy policy" note is done with
	secret, err := o.leadFormSecret(ctx, a)
	if err != nil {
		return err
	}
	f := google.LeadForm{Name: o.leadFormName(t, g), BusinessName: clip(t.Name, 25), Headline: clip("Talk to "+t.Name, 30),
		Description: clip("Leave your name and number and "+t.Name+" will call you back.", 200), PrivacyURL: privacy,
		CTA: "LEARN_MORE", CTADescription: clip("Get a call back", 30), Secret: secret}
	if o.WebhookBase != "" {
		f.WebhookURL = strings.TrimRight(o.WebhookBase, "/") + hookPath + a.ID.String()
	}
	c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindLeadForm, Key: key,
		Title: "Added a Google lead form to \"" + g.CampaignName + "\"", Points: []string{"Asks for name, email and phone", "Leads arrive in MarketFlow"}}
	if general {
		c.Points = append(c.Points, "Shows Codevertex's general privacy policy. To use your own, add its link in Settings, Public profile, before your next form.")
	}
	if strings.EqualFold(t.BusinessType, tenant.BusinessTypeFLP) {
		c.Points = append(c.Points, "Google does not allow lead forms on ads about health care. If it turns the form down for that, your lead page keeps collecting leads.")
	}
	// Until the owner accepts Google's terms every try is refused, so the daily run only reads
	// whether they did. Try again always sends the form, in case Google's answer is behind.
	if !ownerRetry(ctx) {
		if yes, err := ads.LeadFormTermsAccepted(ctx, a.ExternalID); err == nil && !yes {
			c.Status, c.Error = ChangeFailed, leadFormTermsCode+": Google's lead form terms are not accepted yet"
			o.log(ctx, a, c)
			return nil
		}
	}
	link, err := ads.AddLeadForm(ctx, a.ExternalID, g.CampaignID, f)
	if err != nil {
		c.Status, c.Error = ChangeFailed, safeErr(err)
		second := byHand && !leadFormTermsRefusal(c.Error) && strings.Contains(c.Error, "google ads 400") // Google's no, not an outage
		if second {
			c.Error = secondFormRefused + c.Error
		}
		o.log(ctx, a, c)
		if second || leadFormTermsRefusal(c.Error) {
			// Only the owner can accept Google's terms or remove the form made by hand (guide shows the
			// steps). It is no fault of the account, so its other fixes keep their daily run; the form
			// is tried again each day.
			return nil
		}
		return err
	}
	c.Status, c.Undo = ChangeApplied, map[string]any{"campaign_assets": []string{link}, "form_name": f.Name}
	c.Points = append(c.Points, "Its name in Google Ads: "+f.Name)
	o.log(ctx, a, c)
	return nil
}

// hookPath is where Google sends the leads of an account's lead forms, before the account's id.
const hookPath = "/api/v1/public/google-lead-form/"

// ourForm reports a lead form whose leads arrive in MarketFlow for this account.
func ourForm(a *ent.ConnectedAccount, f google.CampaignLeadForm) bool {
	return strings.HasSuffix(f.Webhook, hookPath+a.ID.String())
}

// leadFormName is what the owner reads in Google Ads. The date keeps it apart from a form made for
// the same campaign before: Google keeps the assets of forms that were taken off.
func (o *AutoOptimiser) leadFormName(t *ent.Tenant, g google.AssetGroup) string {
	return clip(t.Name+" lead form", 60) + ", " + clip(firstNonEmptyS(g.CampaignName, "campaign "+g.CampaignID), 60) + ", " + o.now().UTC().Format("2 Jan 2006")
}

// nameLeadForm names a form MarketFlow added before it gave its forms a name (owner, 2026-12-28:
// Google Ads showed the form name as not defined). It is tried once per form, whatever Google says.
func (o *AutoOptimiser) nameLeadForm(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, g google.AssetGroup) error {
	c, row := o.lastChange(ctx, a, KindLeadForm+":"+g.CampaignID)
	if row == nil || c.Status != ChangeApplied || c.Undo["form_name"] != nil {
		return nil
	}
	forms, err := ads.CampaignLeadForms(ctx, a.ExternalID, g.CampaignID)
	if err != nil {
		return err
	}
	if c.Undo == nil {
		c.Undo = map[string]any{}
	}
	c.Undo["form_name"] = ""
	for _, f := range forms {
		if !ourForm(a, f) || f.Name != "" {
			continue
		}
		name := o.leadFormName(t, g)
		if err := ads.NameAsset(ctx, a.ExternalID, f.Asset, name); err != nil {
			o.Logger.Warn("auto-optimiser: lead form not named", zap.String("account", a.ID.String()), zap.Error(err))
			continue
		}
		c.Undo["form_name"] = name
		c.Points = append(c.Points, "Its name in Google Ads: "+name)
	}
	if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
		return fmt.Errorf("%w: %v", errNotSaved, err)
	}
	return nil
}

// leadFormSecret is the account's lead form webhook secret (google_key), made once.
func (o *AutoOptimiser) leadFormSecret(ctx context.Context, a *ent.ConnectedAccount) (string, error) {
	if s, _ := a.Metadata[metaLeadFormKey].(string); len(s) >= 32 {
		return s, nil
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	s := hex.EncodeToString(b)
	if err := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaLeadFormKey: s}); err != nil {
		return "", err
	}
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	a.Metadata[metaLeadFormKey] = s
	return s, nil
}

// exclusions excludes the configured app categories and placements for the whole account.
// retry (an owner-approved run) tries again a change Google refused before.
func (o *AutoOptimiser) exclusions(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, retry bool) error {
	tokens := parseExclusions(svcconfig.Value(ctx, o.H.DB, a.TenantID, KeyExclusions))
	if len(tokens) == 0 {
		return nil
	}
	var have []google.Negative
	loaded := false
	for _, tok := range tokens {
		key := KindExclusions + ":" + tok.Spec
		if o.settledExcept(ctx, a, key, retry || ownerRetry(ctx)) {
			continue
		}
		if !loaded {
			var err error
			if have, err = ads.AccountNegatives(ctx, a.ExternalID); err != nil {
				return err
			}
			loaded = true
		}
		seen := map[google.Negative]bool{}
		for _, n := range have {
			seen[n] = true
		}
		list := tok.List
		if tok.AllApps {
			ids, err := ads.AppCategoryIDs(ctx, a.ExternalID)
			if err != nil {
				return err
			}
			for _, id := range ids {
				list = append(list, google.Negative{AppCategory: id})
			}
		}
		refusedBefore := refusedExclusions(a)
		var add []google.Negative
		for _, n := range list {
			if !seen[n] && !refusedBefore[negativeSpec(n)] {
				add = append(add, n)
			}
		}
		if len(add) == 0 {
			continue
		}
		c := Change{Kind: KindExclusions, Key: key, Title: "Your ads no longer show in low-quality places", Points: []string{tok.Label}}
		criteria, refused, err := ads.AddAccountNegatives(ctx, a.ExternalID, add)
		if len(refused) > 0 {
			o.rememberRefused(ctx, a, refused)
		}
		if err != nil {
			// Logged on its own card (retried after the usual wait), never returned: one exclusion
			// Google will not take must not pause the account's other optimisations (owner,
			// 2026-12-01).
			c.Status, c.Error = ChangeFailed, safeErr(err)
			o.log(ctx, a, c)
			continue
		}
		if len(criteria) == 0 {
			// Every entry left was one Google does not allow (INVALID_MOBILE_APP_CATEGORY): they are
			// remembered and not asked for again, and there is nothing left to do for this exclusion.
			c.Status = ChangeResolved
			c.Title = "Google keeps a few places open to every advertiser"
			c.Points = []string{tok.Label, fmt.Sprintf("Google does not allow excluding %d of them, so MarketFlow stopped asking.", len(refused))}
			o.log(ctx, a, c)
			continue
		}
		c.Status, c.Undo = ChangeApplied, map[string]any{"criteria": criteria}
		if len(refused) > 0 {
			c.Points = append(c.Points, fmt.Sprintf("Google does not allow excluding %d of them; the rest are excluded.", len(refused)))
		}
		o.log(ctx, a, c)
	}
	return nil
}

// metaExclusionsRefused lists the exclusions Google refused on this account (negativeSpec), so the
// optimiser never sends them again.
const metaExclusionsRefused = "google_exclusions_refused"

// negativeSpec names one exclusion: "app:<category id>" or "placement:<url>".
func negativeSpec(n google.Negative) string {
	if n.AppCategory != "" {
		return "app:" + n.AppCategory
	}
	return "placement:" + n.Placement
}

func refusedExclusions(a *ent.ConnectedAccount) map[string]bool {
	out := map[string]bool{}
	for _, v := range strsOf(a.Metadata[metaExclusionsRefused]) {
		out[v] = true
	}
	return out
}

// rememberRefused adds Google's refusals to the account's list (bounded: at most 1,000 entries).
func (o *AutoOptimiser) rememberRefused(ctx context.Context, a *ent.ConnectedAccount, refused []google.Negative) {
	have := refusedExclusions(a)
	list := strsOf(a.Metadata[metaExclusionsRefused])
	for _, n := range refused {
		if s := negativeSpec(n); !have[s] && len(list) < 1000 {
			have[s] = true
			list = append(list, s)
		}
	}
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	a.Metadata[metaExclusionsRefused] = list
	if err := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaExclusionsRefused: list}); err != nil {
		o.Logger.Debug("refused exclusions not kept", zap.Error(err))
	}
}

// exclusionToken is one configured exclusion: every app (each mobile app category Google lists),
// one app category or one placement.
type exclusionToken struct {
	Spec, Label string
	AllApps     bool
	List        []google.Negative
}

// parseExclusions reads "app:all,app:60008,placement:example.com"; "" is the default (every app,
// owner 2026-11-30), "off" none.
func parseExclusions(v string) []exclusionToken {
	v = strings.TrimSpace(v)
	if v == "" {
		v = "app:all"
	}
	if strings.EqualFold(v, "off") {
		return nil
	}
	var out []exclusionToken
	for _, part := range strings.Split(v, ",") {
		kind, val, ok := strings.Cut(strings.TrimSpace(part), ":")
		val = strings.TrimSpace(val)
		spec := kind + ":" + val
		switch {
		case !ok || val == "":
		case kind == "app" && val == "all":
			out = append(out, exclusionToken{Spec: spec, Label: "Every mobile app (all app categories)", AllApps: true})
		case kind == "app":
			out = append(out, exclusionToken{Spec: spec, Label: "Mobile app category " + val, List: []google.Negative{{AppCategory: val}}})
		case kind == "placement":
			out = append(out, exclusionToken{Spec: spec, Label: val, List: []google.Negative{{Placement: val}}})
		}
	}
	return out
}

// conversions makes sure new leads and booked meetings have their own conversion actions and are
// mapped, once the qualified lead is (the setup assistant does that one).
func (o *AutoOptimiser) conversions(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	mapping := googleads.MappingOf(a)
	// The qualified lead conversion is made too when the account has none (owner, 2026-12-07:
	// Hadia's campaign ran with no conversion at all, waiting for a tap on the setup page). It is
	// free, changes no spend and is undone with the mapping.
	key := KindConversions + ":NewLead+Booking"
	if mapping["Lead"] == "" {
		key = KindConversions + ":Lead+NewLead+Booking"
	}
	// Either key settles it: once the lead conversion is made the key changes, and the change must
	// not run again (or after an Undo).
	if o.settled(ctx, a, key) || o.settled(ctx, a, KindConversions+":Lead+NewLead+Booking") {
		return nil
	}
	need := map[string]bool{"Lead": mapping["Lead"] == "", "NewLead": mapping["NewLead"] == "",
		"Booking": mapping["Booking"] == "" || mapping["Booking"] == mapping["Lead"]}
	if !need["Lead"] && !need["NewLead"] && !need["Booking"] {
		return nil
	}
	actions, err := ads.SetupActions(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	cust, err := ads.CustomerInfo(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	cfg := LoadConfig(ctx, o.H.DB, a.TenantID)
	next := map[string]string{}
	for k, v := range mapping {
		next[k] = v
	}
	var points []string
	for _, ev := range []string{"Lead", "NewLead", "Booking"} {
		if !need[ev] {
			continue
		}
		name, category := cfg.ActionName, cfg.ActionCategory
		if ev != "Lead" {
			name, category = conversionNames[ev][0], conversionNames[ev][1]
		}
		rn := ""
		for _, x := range actions {
			if strings.EqualFold(x.Name, name) {
				rn = x.ResourceName
			}
		}
		if rn == "" {
			if rn, err = ads.CreateOfflineAction(ctx, a.ExternalID, google.NewAction{Name: name, Category: category,
				Currency: firstNonEmptyS(cust.Currency, "KES"), Value: cfg.ActionValue, WindowDays: cfg.WindowDays}); err != nil {
				o.log(ctx, a, Change{Kind: KindConversions, Key: key, Status: ChangeFailed, Error: safeErr(err), Title: "Could not create \"" + name + "\""})
				return err
			}
			points = append(points, "Created the conversion \""+name+"\"")
		}
		next[ev] = rn
		points = append(points, map[string]string{"Lead": "Qualified leads from a Google ad are sent to \"" + name + "\"",
			"NewLead": "New leads from a Google ad are sent to \"" + name + "\"",
			"Booking": "Booked meetings are sent to \"" + name + "\""}[ev])
	}
	clean, bad := googleads.CleanMapping(a.ExternalID, next)
	if bad != "" {
		return fmt.Errorf("%s", bad)
	}
	prev := map[string]any{}
	for k, v := range mapping {
		prev[k] = v
	}
	if err := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{googleads.MetaConversionActions: clean}); err != nil {
		return err
	}
	o.log(ctx, a, Change{Kind: KindConversions, Key: key, Status: ChangeApplied, Title: "Google now hears about new leads and booked meetings",
		Points: points, Undo: map[string]any{"mapping": prev}})
	return nil
}

// RunLeadReady runs the lead-ready fixes on one account now (the internal route, for a change the
// owner approved), and returns the changes it logged.
func (o *AutoOptimiser) RunLeadReady(ctx context.Context, a *ent.ConnectedAccount, opt LeadReadyOptions) ([]Change, error) {
	ads, err := o.H.googleAds(ctx, a)
	if err != nil {
		return nil, err
	}
	t, err := o.H.DB.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return nil, err
	}
	runErr := o.leadReady(ctx, ads, a, t, opt)
	return o.recent(ctx, a, 20), runErr
}

// ReadBack is what Google holds for one campaign after a run: its asset groups with their final
// URLs, its asset automation settings, whether it has a lead form, and the account's exclusions.
func (o *AutoOptimiser) ReadBack(ctx context.Context, a *ent.ConnectedAccount, campaignID string) map[string]any {
	out := map[string]any{}
	ads, err := o.H.googleAds(ctx, a)
	if err != nil {
		out["error"] = safeErr(err)
		return out
	}
	if campaignID != "" {
		if g, err := ads.CampaignGroups(ctx, a.ExternalID, campaignID); err == nil {
			out["asset_groups"] = g
		} else {
			out["asset_groups_error"] = safeErr(err)
		}
		if has, err := ads.HasCampaignLeadForm(ctx, a.ExternalID, campaignID); err == nil {
			out["lead_form"] = has
		}
		if camps, err := ads.AutomationSettings(ctx, a.ExternalID); err == nil {
			for _, c := range camps {
				if c.ID == campaignID {
					out["automation"] = c.Settings
				}
			}
		}
	}
	if n, err := ads.AccountNegatives(ctx, a.ExternalID); err == nil {
		out["account_exclusions"] = len(n)
	}
	if fresh, err := o.H.DB.ConnectedAccount.Get(ctx, a.ID); err == nil {
		out["conversion_mapping"] = fresh.Metadata["conversion_actions"]
	}
	return out
}

// recent is the account's newest logged changes.
func (o *AutoOptimiser) recent(ctx context.Context, a *ent.ConnectedAccount, n int) []Change {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(n).All(ctx)
	if err != nil {
		return nil
	}
	out := make([]Change, 0, len(rows))
	for _, r := range rows {
		c := changeOf(r)
		c.Undo = nil
		out = append(out, c)
	}
	return out
}

// closePending marks the account's pending notes of a key as no longer needed.
func (o *AutoOptimiser) closePending(ctx context.Context, a *ent.ConnectedAccount, key string) {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
			payloadIs("key", key), payloadIs("status", ChangePending)).Limit(10).All(ctx)
	if err != nil {
		return
	}
	for _, r := range rows {
		c := changeOf(r)
		c.Status = ChangeExpired
		_, _ = r.Update().SetPayload(c.payload()).Save(ctx)
	}
}
