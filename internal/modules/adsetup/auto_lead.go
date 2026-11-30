package adsetup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Lead-ready Google campaigns (owner, 2026-11-30, from "Codevertex Software Campaign": 122 clicks,
// no lead, tracking set up correctly). Four free changes, each logged with Undo, for every tenant:
//  1. the asset groups' final URL moves from the website's home page to a MarketFlow lead page (the
//     tenant's ads.lead_page_url, else its newest published lead page), and Google's final URL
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
	KeyAutoLeadReady  = "ads.auto_optimise.google_lead_ready"    // on (default) or off
	KeyLeadPageURL    = "ads.lead_page_url"                      // tenant: where ad clicks go
	KeyLeadPageClicks = "ads.auto_optimise.lead_page_min_clicks" // default 100
	KeyExclusions     = "ads.auto_optimise.google_exclusions"    // "app:69500,placement:example.com"
	metaLeadFormKey   = "lead_form_secret"                       // connected account metadata
	urlExpansionType  = "FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION"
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
}

// leadReady runs the four fixes on one account.
func (o *AutoOptimiser) leadReady(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, opt LeadReadyOptions) error {
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, safeErr(err))
		}
	}
	note(o.conversions(ctx, ads, a))
	note(o.exclusions(ctx, ads, a))
	results, err := ads.CampaignResults(ctx, a.ExternalID, "LAST_30_DAYS")
	note(err)
	groups, err := ads.AssetGroups(ctx, a.ExternalID)
	note(err)
	urls, err := ads.GroupFinalURLs(ctx, a.ExternalID)
	note(err)
	page := strings.TrimSpace(opt.LeadPageURL)
	if page == "" {
		page = o.leadPage(ctx, t)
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
		ready := opt.Approved || (res.Clicks >= minClicks && res.Conversions == 0)
		if page != "" {
			note(o.leadPageFor(ctx, ads, a, g, urls[g.ID], page, ready))
		}
		if !formDone[g.CampaignID] {
			formDone[g.CampaignID] = true
			note(o.leadForm(ctx, ads, a, t, g))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// leadPage is where a tenant's ad clicks go: its own setting, else the newest published lead page.
func (o *AutoOptimiser) leadPage(ctx context.Context, t *ent.Tenant) string {
	if u := strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, t.ID, KeyLeadPageURL)); httpsURL(u) {
		return u
	}
	if o.LeadPage != nil {
		return o.LeadPage(ctx, t)
	}
	return ""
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
func (o *AutoOptimiser) leadPageFor(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, g google.AssetGroup, have []string, page string, ready bool) error {
	if len(have) > 0 && strings.EqualFold(have[0], page) {
		return o.expansionOff(ctx, ads, a, g.CampaignID, g.CampaignName) // approved earlier: finish the change
	}
	if len(have) == 0 || !homePage(have[0]) {
		return nil
	}
	key := KindLeadPage + ":" + g.ID
	if o.settled(ctx, a, key) {
		return nil
	}
	c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindLeadPage, Key: key,
		Title:  "Ads in \"" + g.Name + "\" now open your lead page",
		Points: []string{"Was: " + have[0], "Now: " + page}}
	if !ready {
		if o.pending(ctx, a, key) {
			return nil
		}
		c.Status, c.Title = ChangePending, "Send the clicks of \""+g.Name+"\" to your lead page"
		c.Undo = map[string]any{"group_id": g.ID, "urls": have, "urls_new": []string{page}}
		o.log(ctx, a, c)
		return nil
	}
	if err := ads.SetGroupFinalURLs(ctx, a.ExternalID, g.ID, []string{page}); err != nil {
		c.Status, c.Error = ChangeFailed, safeErr(err)
		o.log(ctx, a, c)
		return err
	}
	c.Status, c.Undo = ChangeApplied, map[string]any{"group_id": g.ID, "urls": have, "urls_new": []string{page}}
	o.log(ctx, a, c)
	return o.expansionOff(ctx, ads, a, g.CampaignID, g.CampaignName)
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

// leadForm adds a lead form asset to a campaign that has none.
func (o *AutoOptimiser) leadForm(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, g google.AssetGroup) error {
	privacy := strings.TrimSpace(fmt.Sprint(t.Metadata["privacy_url"]))
	if !httpsURL(privacy) || g.CampaignID == "" {
		return nil // Google needs the business's own privacy policy
	}
	key := KindLeadForm + ":" + g.CampaignID
	if o.settled(ctx, a, key) {
		return nil
	}
	has, err := ads.HasCampaignLeadForm(ctx, a.ExternalID, g.CampaignID)
	if err != nil || has {
		return err
	}
	secret, err := o.leadFormSecret(ctx, a)
	if err != nil {
		return err
	}
	f := google.LeadForm{BusinessName: clip(t.Name, 25), Headline: clip("Talk to "+t.Name, 30),
		Description: clip("Leave your name and number and "+t.Name+" will call you back.", 200), PrivacyURL: privacy,
		CTA: "LEARN_MORE", CTADescription: clip("Get a call back", 30), Secret: secret}
	if o.WebhookBase != "" {
		f.WebhookURL = strings.TrimRight(o.WebhookBase, "/") + "/api/v1/public/google-lead-form/" + a.ID.String()
	}
	c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindLeadForm, Key: key,
		Title: "Added a Google lead form to \"" + g.CampaignName + "\"", Points: []string{"Asks for name, email and phone", "Leads arrive in MarketFlow"}}
	link, err := ads.AddLeadForm(ctx, a.ExternalID, g.CampaignID, f)
	if err != nil {
		c.Status, c.Error = ChangeFailed, safeErr(err)
		o.log(ctx, a, c)
		return err
	}
	c.Status, c.Undo = ChangeApplied, map[string]any{"campaign_assets": []string{link}}
	o.log(ctx, a, c)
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
func (o *AutoOptimiser) exclusions(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	want := parseExclusions(svcconfig.Value(ctx, o.H.DB, a.TenantID, KeyExclusions))
	if len(want) == 0 {
		return nil
	}
	have, err := ads.AccountNegatives(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	seen := map[google.Negative]bool{}
	for _, n := range have {
		seen[n] = true
	}
	var add []google.Negative
	var points []string
	for _, n := range want {
		key := KindExclusions + ":" + n.AppCategory + n.Placement
		if seen[n] || o.settled(ctx, a, key) {
			continue
		}
		add = append(add, n)
		if n.AppCategory == "69500" {
			points = append(points, "Every mobile app")
		} else if n.AppCategory != "" {
			points = append(points, "Mobile app category "+n.AppCategory)
		} else {
			points = append(points, n.Placement)
		}
	}
	if len(add) == 0 {
		return nil
	}
	keys := make([]string, 0, len(add))
	for _, n := range add {
		keys = append(keys, n.AppCategory+n.Placement)
	}
	c := Change{Kind: KindExclusions, Key: KindExclusions + ":" + strings.Join(keys, "+"), Title: "Your ads no longer show in low-quality places", Points: points}
	criteria, err := ads.AddAccountNegatives(ctx, a.ExternalID, add)
	if err != nil {
		c.Status, c.Error = ChangeFailed, safeErr(err)
		o.log(ctx, a, c)
		return err
	}
	c.Status, c.Undo = ChangeApplied, map[string]any{"criteria": criteria}
	o.log(ctx, a, c)
	// Each exclusion is settled on its own key too, so an undo is never re-applied.
	for _, n := range add {
		if k := KindExclusions + ":" + n.AppCategory + n.Placement; k != c.Key {
			o.log(ctx, a, Change{Kind: KindExclusions, Key: k, Status: ChangeApplied, Title: "Excluded " + n.AppCategory + n.Placement, Points: []string{"Part of the change above"}})
		}
	}
	return nil
}

// parseExclusions reads "app:69500,placement:example.com"; "" is the default (every app), "off" none.
func parseExclusions(v string) []google.Negative {
	v = strings.TrimSpace(v)
	if v == "" {
		v = "app:69500"
	}
	if strings.EqualFold(v, "off") {
		return nil
	}
	var out []google.Negative
	for _, part := range strings.Split(v, ",") {
		kind, val, ok := strings.Cut(strings.TrimSpace(part), ":")
		val = strings.TrimSpace(val)
		switch {
		case !ok || val == "":
		case kind == "app":
			out = append(out, google.Negative{AppCategory: val})
		case kind == "placement":
			out = append(out, google.Negative{Placement: val})
		}
	}
	return out
}

// conversions makes sure new leads and booked meetings have their own conversion actions and are
// mapped, once the qualified lead is (the setup assistant does that one).
func (o *AutoOptimiser) conversions(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	mapping := googleads.MappingOf(a)
	if mapping["Lead"] == "" {
		return nil // tracking is not set up yet: the setup assistant's checklist leads the way
	}
	key := KindConversions + ":NewLead+Booking"
	if o.settled(ctx, a, key) {
		return nil
	}
	need := map[string]bool{"NewLead": mapping["NewLead"] == "", "Booking": mapping["Booking"] == "" || mapping["Booking"] == mapping["Lead"]}
	if !need["NewLead"] && !need["Booking"] {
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
	for _, ev := range []string{"NewLead", "Booking"} {
		if !need[ev] {
			continue
		}
		name, category := conversionNames[ev][0], conversionNames[ev][1]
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
		points = append(points, map[string]string{"NewLead": "New leads from a Google ad are sent to \"" + name + "\"",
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
