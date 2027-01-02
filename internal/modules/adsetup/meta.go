package adsetup

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
)

// metaPage is a connected Facebook Page and its token.
type metaPage struct {
	ID, Name, Token string
	// NoWhatsApp: Meta lately refused an ad of this Page for its missing WhatsApp number (metalock).
	NoWhatsApp bool
	// WhatsAppAt is when Meta last took an ad set of this Page that opens WhatsApp, zero when none:
	// the only proof of a linked number Meta gives (confirm.go).
	WhatsAppAt time.Time
}

// metaInput is everything a Meta checklist needs.
type metaInput struct {
	Client *meta.Client
	Token  string
	ActID  string
	Scopes []string // granted permissions; empty when not recorded
	Pages  []metaPage
	// SendingTo is the pixel MarketFlow already sends conversions to ("" when none).
	SendingTo string
	// StartSending stores the pixel MarketFlow sends conversions to.
	StartSending func(ctx context.Context, pixelID string) error
	Website      string
	// ReconnectURL is the MarketFlow page to connect again on. Web reads public pages, TXT the
	// domain's own DNS records; either may be nil.
	ReconnectURL string
	Web          *http.Client
	TXT          func(ctx context.Context, host string) ([]string, error)
	Business     string
	BusinessType string
	Now          time.Time
	Cfg          Config
	// LockedAt is when Facebook last refused every change to this account (metalock), zero when it
	// did not; TestedAt is when Facebook passed MarketFlow's test ad after that (confirm.go).
	LockedAt, TestedAt time.Time
	// AdsRunOn names the account this business's ads run on when that is another one (adaccounts):
	// the pixel and the events belong there, so nothing is set up by itself here.
	AdsRunOn string
	// Tax is what Meta takes off money loaded on this account, in percent (adsmanager.PrepaidTax); nil
	// when it is not known.
	Tax func(a *meta.AdAccount) float64
	// Privacy is the business's own privacy policy, or the platform's when it has none (OwnPrivacy
	// false; creative.TenantPrivacyURL). Portal is where MarketFlow's public pages are served.
	Privacy    string
	OwnPrivacy bool
	Portal     string

	home func() string // the website's home page, read once
}

// homePage is the HTML of the business's home page, "" when it has none or it does not open.
func (in metaInput) homePage(ctx context.Context) string {
	if in.home != nil {
		return in.home()
	}
	if host := hostOf(in.Website); host != "" {
		return pageBody(ctx, in.Web, "https://"+host)
	}
	return ""
}

// ownHost is the domain of the business's own website, "" when it has none: the pages MarketFlow
// serves for it are not a site of its own.
func (in metaInput) ownHost() string {
	if h := hostOf(in.Website); h != hostOf(in.Portal) {
		return h
	}
	return ""
}

// privacyLink is the policy a form names: the business's own link, else the one its website shows,
// else the platform's.
func (in metaInput) privacyLink(ctx context.Context) string {
	if in.OwnPrivacy {
		return in.Privacy
	}
	if in.ownHost() != "" {
		if u := in.privacyPage(ctx); u != "" {
			return u
		}
	}
	return in.Privacy
}

// lockItem is Facebook's lock, shown only after it was met: reading the account does not tell it.
func (in metaInput) lockItem() []Item {
	if in.LockedAt.IsZero() {
		return nil
	}
	how := adsmanager.OwnerRemedy(in.ActID, false)
	if in.TestedAt.After(in.LockedAt) {
		return []Item{{Key: "meta.lock", Title: "Facebook passed MarketFlow's test ad", Status: StatusInfo,
			Detail: "Facebook refused a new ad on " + in.LockedAt.Format("2 January") + ", and passed a test on " + in.TestedAt.Format("2 January") + ". Now open the ad that failed and press Try again. If Facebook refuses it once more, the steps come back here."}}
	}
	return []Item{{Key: "meta.lock", Title: how.Title, Status: StatusAction,
		Detail: "On " + in.LockedAt.Format("2 January") + " Facebook refused a new ad on this ad account. " + how.Text + " Press Check again when you have done it: MarketFlow then asks Facebook with a test that makes no ad and costs nothing.",
		Steps:  how.Steps, Links: how.Links, Link: &Link{Label: how.Links[0].Label, URL: how.Links[0].URL}}}
}

// may reports whether the person granted a permission; unknown scopes are left to Meta to judge.
func (in metaInput) may(scope string) bool {
	if len(in.Scopes) == 0 {
		return true
	}
	for _, s := range in.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// guard drops a fix MarketFlow has no permission for and says so.
func (in metaInput) guard(it Item, scope string) Item {
	if it.Fix != nil && !in.may(scope) {
		it.Fix = nil
		it.Detail += " MarketFlow cannot do it for you: Meta has not granted it the permission " + scope + " on this connection."
	}
	return it
}

func metaChecklist(ctx context.Context, in metaInput) []Item {
	var (
		acc                                        *meta.AdAccount
		pixels                                     []meta.Pixel
		promote                                    []string
		bizID, privacy                             string
		proven                                     bool
		ads                                        []meta.ProblemAd
		quality                                    []meta.MatchQuality
		eAcc, ePix, ePromote, eDom, eAds, eQuality error
		tasks                                      map[string][]string
		eTasks                                     error
	)
	c, cfg := in.Client, in.Cfg
	in.home = sync.OnceValue(func() string { return metaInput{Website: in.Website, Web: in.Web}.homePage(ctx) })
	together(
		func() { acc, eAcc = c.AdAccountHealth(ctx, in.Token, in.ActID) },
		func() { pixels, ePix = c.Pixels(ctx, in.Token, in.ActID) },
		func() { promote, ePromote = c.PromotePages(ctx, in.Token, in.ActID) },
		func() { tasks, eTasks = c.PageTasks(ctx, in.Token) },
		func() { bizID, eDom = c.AdAccountBusiness(ctx, in.Token, in.ActID) },
		func() { proven = in.domainProven(ctx) },
		func() { privacy = in.privacyLink(ctx) },
		func() { ads, eAds = c.ProblemAds(ctx, in.Token, in.ActID) },
		func() {
			if in.SendingTo != "" {
				quality, eQuality = c.DatasetQuality(ctx, in.Token, in.SendingTo)
			}
		},
	)
	items := in.lockItem()
	if eAcc != nil {
		items = append(items, unread("meta.account", "Ad account active", "Meta", eAcc, cfg.link("meta_quality", "Open account quality", in.ActID)))
	} else {
		items = append(items, in.accountItem(acc), in.fundingItem(acc))
		if !acc.IsPrepayAccount { // a prepaid account has money on it, not a limit (adsmanager.AccountMoney)
			items = append(items, in.capItem(acc))
		}
		items = append(items, in.contactItem(acc))
	}
	pixel, capi := in.pixelItem(ctx, pixels, ePix), in.capiItem(pixels, ePix, quality, eQuality)
	if acc != nil && acc.AccountStatus != meta.AccountActive {
		pixel.manual() // Meta stopped the account: first things first, and its owner decides
		capi.manual()
	}
	items = append(items, pixel, capi)
	items = append(items, in.pageLinkItem(promote, ePromote, tasks, eTasks))
	pageItems := make([][]Item, len(in.Pages))
	reads := make([]func(), len(in.Pages))
	for i, p := range in.Pages {
		reads[i] = func() { pageItems[i] = in.pageItems(ctx, p, privacy) }
	}
	together(reads...)
	for _, p := range pageItems {
		items = append(items, p...)
	}
	items = append(items, in.domainItem(bizID, proven, eDom), in.policyItem(ads, eAds))
	return seal(items)
}

// metaAccountStatus explains account_status (Marketing API, Ad Account reference).
var metaAccountStatus = map[int]string{
	2:   "Meta disabled this ad account",
	3:   "this ad account has an unpaid balance",
	7:   "Meta is reviewing this ad account",
	8:   "a payment on this ad account is still pending",
	9:   "this ad account has a short time left to pay",
	100: "this ad account is closing",
	101: "this ad account is closed",
}

func (in metaInput) accountItem(a *meta.AdAccount) Item {
	it := Item{Key: "meta.account", Title: "Ad account active"}
	if a.AccountStatus == meta.AccountActive {
		it.Status, it.Detail = StatusOK, "Meta has this ad account active."
		return it
	}
	why := metaAccountStatus[a.AccountStatus]
	if why == "" {
		why = "Meta gives this ad account status " + strconv.Itoa(a.AccountStatus)
	}
	it.Status = StatusAction
	it.Link = in.Cfg.link("meta_quality", "Open account quality", in.ActID)
	if a.AccountStatus == 3 || a.AccountStatus == 8 || a.AccountStatus == 9 {
		it.Link = in.Cfg.link("meta_billing", "Open Meta billing", in.ActID)
	}
	it.Detail = "Ads may not run: " + why + ". Open the page to see what Meta asks for."
	return it
}

// amount formats a Meta minor unit amount; every currency MarketFlow sells in has two decimals on
// Meta except the zero decimal ones.
func amount(minor, currency string) string {
	n, err := strconv.ParseFloat(minor, 64)
	if err != nil {
		return ""
	}
	switch currency {
	case "UGX", "RWF", "BIF", "JPY", "KRW", "CLP", "XAF", "XOF", "VND", "PYG":
		return fmt.Sprintf("%s %.0f", currency, n)
	}
	return fmt.Sprintf("%s %.2f", currency, n/100)
}

func (in metaInput) fundingItem(a *meta.AdAccount) Item {
	it := Item{Key: "meta.funding", Title: "Payment method"}
	l := in.Cfg.link("meta_billing", "Open Meta billing", in.ActID)
	m, known := adsmanager.MoneyLeft(a)
	switch {
	case known && m.Prepaid:
		it.Title = "Money on the ad account"
		if m.Left > 0 {
			it.Status, it.Detail = StatusOK, fmt.Sprintf("You pay Meta before ads run. %s %d of the money you loaded is left.", m.Currency, m.Left)
			return it
		}
		it.Status, it.Link = StatusAction, in.Cfg.link("meta_billing", "Add money on Meta", in.ActID)
		it.Detail = "You pay Meta before ads run. The " + amount(a.SpendCap, a.Currency) + " you loaded so far is spent, so Meta has stopped your ads. Add money and they go on."
		tax := 0.0
		if in.Tax != nil {
			tax = in.Tax(a)
		}
		it.Steps = append(adsmanager.AddMoneySteps(a.Currency, 0, tax), "Come back here and press Check again.")
	case a.FundingSource == "" && a.FundingDetails == nil:
		it.Status, it.Link = StatusAction, l
		it.Detail = "Meta shows no payment method on this ad account. Add one before you run ads. If you already have, ask a person with full control of the ad account to connect it."
	case a.IsPrepayAccount:
		it.Status, it.Link = StatusInfo, l
		it.Detail = "You pay before ads run. Check that the balance covers your next ad on Meta's billing page."
	default:
		it.Status, it.Detail = StatusOK, "A payment method is set up. Meta charges it as your ads run."
	}
	return it
}

func (in metaInput) capItem(a *meta.AdAccount) Item {
	it := Item{Key: "meta.spend_cap", Title: "Account spending limit"}
	l := in.Cfg.link("meta_billing", "Open Meta billing", in.ActID)
	limit, _ := strconv.ParseFloat(a.SpendCap, 64)
	spent, _ := strconv.ParseFloat(a.AmountSpent, 64)
	switch {
	case limit <= 0:
		it.Status, it.Link, it.Confirm = StatusInfo, l, true
		it.Detail = "No limit is set. A limit is a safety net: Meta stops every ad once the account has spent that much. You set it on Meta's billing page."
	case spent >= limit:
		it.Status, it.Link = StatusAction, l
		it.Detail = "The account has reached its limit of " + amount(a.SpendCap, a.Currency) + ", so Meta has stopped your ads. Raise or reset the limit on Meta's billing page."
	default:
		left := strconv.FormatFloat(limit-spent, 'f', 0, 64)
		it.Status, it.Detail = StatusOK, "The limit is "+amount(a.SpendCap, a.Currency)+", with "+amount(left, a.Currency)+" left."
		return it
	}
	// The limit is set through the API (owner, 2026-12-07: automate instead of sending people to
	// Meta). It only ever stops spending, so it is a reviewed fix like the others. Meta allows 10
	// changes a day per account; its answer is shown when it refuses.
	cur := strings.ToUpper(strings.TrimSpace(a.Currency))
	off := meta.Offset(cur)
	label := "Set the limit"
	if limit > 0 {
		label = "Raise the limit"
	}
	it.Fix = &Fix{Label: label, Changes: []string{
		"Set this ad account's spending limit. Meta stops every ad on the account once it has spent that much in total.",
		"So far the account has spent " + amount(a.AmountSpent, a.Currency) + "; the limit must be more than that.",
		"Nothing is charged. You can change or remove the limit later on Meta's billing page.",
	}, Fields: []Field{{Key: "limit", Label: "Limit in " + cur, Max: 15, Required: true}},
		run: func(ctx context.Context, v map[string]string) error {
			n, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(v["limit"]), ",", ""), 64)
			units := int64(n*off + 0.5)
			if err != nil || n <= 0 {
				return badInput("type the limit as a number, for example 50")
			}
			if float64(units) <= spent {
				return badInput("the limit must be more than the %s already spent", amount(a.AmountSpent, a.Currency))
			}
			return in.Client.SetAccountSpendCap(ctx, in.Token, in.ActID, cur, units, "")
		}}
	return in.guard(it, "ads_management")
}

// contactItem shows the business details on the ad account. Meta's API only reads them, so the
// owner checks them on Meta's payment settings page (owner, 2026-12-07: link to where they are set).
func (in metaInput) contactItem(a *meta.AdAccount) Item {
	it := Item{Key: "meta.contact", Title: "Business details on the ad account", Status: StatusInfo,
		Link: in.Cfg.link("meta_billing", "Check them on Meta", in.ActID)}
	var have []string
	for _, s := range []string{a.BusinessName, a.BusinessStreet, a.BusinessCity} {
		if s = strings.TrimSpace(s); s != "" {
			have = append(have, s)
		}
	}
	switch len(have) {
	case 0:
		it.Detail = "Meta shows no business name or address on this ad account. Meta prints them on receipts and uses them in its reviews."
	case 3:
		it.Status, it.Link, it.Detail = StatusOK, nil, "Meta has: "+strings.Join(have, ", ")+"."
		return it
	default:
		it.Detail = "Meta has only: " + strings.Join(have, ", ") + ". Meta prints the business name and address on receipts and uses them in its reviews."
	}
	it.Confirm = true
	it.Steps = []string{"Open the link and choose Business info.", "Check the business name, address and contact email, and correct them there."}
	return it
}

// usablePixel is the pixel MarketFlow sends to: the one that heard something last among those Meta
// still lets the account use.
func usablePixel(pixels []meta.Pixel) (meta.Pixel, bool) {
	var best meta.Pixel
	var last time.Time
	for _, p := range pixels {
		at, _ := metaTime(p.LastFired)
		if !p.Unavailable && (best.ID == "" || at.After(last)) {
			best, last = p, at
		}
	}
	return best, best.ID != ""
}

func (in metaInput) pixelItem(ctx context.Context, pixels []meta.Pixel, err error) Item {
	it := Item{Key: "meta.pixel", Title: "Pixel (dataset)"}
	l := in.Cfg.link("meta_events", "Open Events Manager", in.ActID)
	if err != nil {
		return unread(it.Key, it.Title, "Meta", err, l)
	}
	if len(pixels) == 0 {
		it.Status, it.Detail = StatusAction, "This ad account has no pixel, so Meta cannot learn what people do after they click."
		if in.AdsRunOn != "" {
			it.Status, it.Detail = StatusInfo, "Your ads run on the account \""+in.AdsRunOn+"\", and its pixel is the one that counts. This account needs none until your ads run on it."
		}
		it.Fix = &Fix{Label: "Create the pixel", Auto: in.AdsRunOn == "" && in.SendingTo == "", Changes: []string{
			"Create one pixel on this ad account. A pixel cannot be deleted later.",
			"No ad is created. MarketFlow then sends it your qualified leads and your sales from its own server, so nothing is added to your pages.",
		}, Fields: []Field{{Key: "name", Label: "Pixel name", Value: clip(strings.TrimSpace(in.Business+" pixel"), 60), Max: 60, Required: true}},
			run: func(ctx context.Context, v map[string]string) error {
				_, err := in.Client.CreatePixel(ctx, in.Token, in.ActID, v["name"])
				return err
			}}
		return in.guard(it, "ads_management")
	}
	fed := false // MarketFlow sends to one of this account's pixels
	for _, p := range pixels {
		if p.Unavailable {
			continue
		}
		if t, ok := metaTime(p.LastFired); ok && in.Now.Sub(t) <= in.Cfg.PixelQuiet {
			it.Status, it.Detail = StatusOK, "The pixel \""+p.Name+"\" is receiving events."
			return it
		}
		fed = fed || p.ID == in.SendingTo
	}
	host := in.ownHost()
	switch {
	case !fed && in.AdsRunOn != "":
		it.Status, it.Detail = StatusInfo, "Your ads run on the account \""+in.AdsRunOn+"\", and its pixel is the one that counts. The pixel of this account has heard nothing lately."
	case !fed:
		it.Status, it.Link = StatusWarning, l
		it.Detail = "The pixel has heard nothing lately. That ends once MarketFlow sends your leads to it, the check below."
		it.Steps = []string{"Nothing to do here. Look at the check \"MarketFlow sends your leads to Meta\" below."}
	case host == "" || carriesPixel(in.homePage(ctx), pixels):
		it.Status = StatusOK
		it.Detail = "MarketFlow feeds this pixel from its own server with your qualified leads and your sales. It has heard nothing lately because there was none to tell."
	default:
		it.Status, it.Link, it.Confirm = StatusInfo, l, true
		it.Detail = "MarketFlow feeds this pixel with your qualified leads and your sales. Your own website " + host + " does not carry it. If you can edit that site, add it there too, and Meta also learns from your visitors there."
		it.Steps = []string{
			"Open Events Manager with the button and pick the pixel named \"" + pixelName(pixels, in.SendingTo) + "\".",
			"Press Set up, then Install the code on your website, and copy the code Meta shows.",
			"Paste it into the head part of " + host + ", or give it to the person who looks after the site.",
			"Open your website once, then press Check again here.",
		}
	}
	return it
}

// carriesPixel reports whether a page's HTML holds the code of one of the pixels.
func carriesPixel(page string, pixels []meta.Pixel) bool {
	for _, p := range pixels {
		if p.ID != "" && strings.Contains(page, p.ID) {
			return true
		}
	}
	return false
}

func pixelName(pixels []meta.Pixel, id string) string {
	for _, p := range pixels {
		if p.ID == id && p.Name != "" {
			return p.Name
		}
	}
	return id
}

// metaTime reads Meta's "2026-11-20T10:00:00+0000".
func metaTime(s string) (time.Time, bool) {
	for _, f := range []string{"2006-01-02T15:04:05-0700", time.RFC3339} {
		if t, err := time.Parse(f, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (in metaInput) capiItem(pixels []meta.Pixel, ePix error, quality []meta.MatchQuality, eQuality error) Item {
	it := Item{Key: "meta.conversions_api", Title: "MarketFlow sends your leads to Meta"}
	l := in.Cfg.link("meta_events", "Open Events Manager", in.ActID)
	if in.SendingTo == "" {
		it.Status = StatusWarning
		if ePix != nil {
			return unread(it.Key, it.Title, "Meta", ePix, l)
		}
		if len(pixels) == 0 {
			it.Detail = "First create the pixel (the check above). Then MarketFlow can send your leads to it."
			if in.AdsRunOn != "" {
				it.Status, it.Detail = StatusInfo, "Nothing to do here: your ads run on the account \""+in.AdsRunOn+"\"."
			}
			return it
		}
		p, ok := usablePixel(pixels)
		if !ok {
			it.Link = l
			it.Detail = "Meta does not let this account use its pixel any more, so MarketFlow has nothing to send your leads to."
			it.Steps = []string{"Open Events Manager with the button and read the notice on the pixel.", "Ask for a review there, or give this ad account access to another pixel.", "Come back here and press Check again."}
			return it
		}
		it.Detail = "Meta does not hear about the leads MarketFlow records, so it cannot look for more people like them."
		if in.Cfg.AutoLeads && !in.Cfg.sendsLeads(in.BusinessType) {
			it.Detail += " MarketFlow leaves this one to you: Meta accepts nothing that tells of a person's health, so press the button only if your leads do not."
		}
		if in.AdsRunOn != "" {
			it.Status, it.Detail = StatusInfo, "MarketFlow sends your leads to the pixel of the account your ads run on, \""+in.AdsRunOn+"\". Choose this one instead only if your ads move here."
		}
		it.Fix = &Fix{Label: "Send leads to Meta", Auto: in.AdsRunOn == "" && in.Cfg.sendsLeads(in.BusinessType), Changes: []string{
			"Send MarketFlow's leads, bookings and sales to the pixel \"" + p.Name + "\" (" + p.ID + ").",
			"Meta receives each person's email and phone as a one-way code (SHA-256) and, when there is one, the ad click id. Your privacy policy must say that you share this with Meta.",
			"Only MarketFlow's own setting changes. No ad is created.",
		}, run: func(ctx context.Context, _ map[string]string) error { return in.StartSending(ctx, p.ID) }}
		return in.guard(it, "ads_management")
	}
	if ePix == nil && in.AdsRunOn != "" && pixelName(pixels, in.SendingTo) == in.SendingTo {
		// The pixel is another account's, whose own page shows how well it does.
		it.Status, it.Detail = StatusOK, "MarketFlow sends your leads to the pixel of the account your ads run on, \""+in.AdsRunOn+"\"."
		return it
	}
	if eQuality != nil {
		u := unread(it.Key, it.Title, "Meta", eQuality, l)
		u.Detail = "MarketFlow sends leads to pixel " + in.SendingTo + ". How well Meta matches them to people could not be read: " + u.Detail
		return u
	}
	it.Status, it.Detail = StatusOK, "MarketFlow sends leads to pixel "+in.SendingTo+"."
	if len(quality) == 0 {
		it.Detail += " Meta has no match score yet; it needs some events first."
	}
	for _, q := range quality {
		it.Points = append(it.Points, fmt.Sprintf("%s: match score %.1f out of 10", q.Event, q.Score))
		if q.Score < in.Cfg.MatchMin {
			it.Status, it.Link = StatusWarning, l
			it.Detail = fmt.Sprintf("Meta can match fewer people than it should (aim for %.0f or more). Ask for both an email and a phone number on your forms.", in.Cfg.MatchMin)
		}
	}
	return it
}

func (in metaInput) pageLinkItem(promote []string, err error, tasks map[string][]string, tasksErr error) Item {
	it := Item{Key: "meta.page", Title: "Facebook Page linked"}
	l := in.Cfg.link("meta_pages", "Open Page settings", in.ActID)
	if len(in.Pages) == 0 {
		it.Status, it.Detail = StatusAction, "No Facebook Page is connected to MarketFlow. Ads need one: connect Meta again and tick your Page."
		it.Link = &Link{Label: "Open Connected accounts", URL: in.ReconnectURL}
		return it
	}
	if err != nil {
		return unread(it.Key, it.Title, "Meta", err, l)
	}
	can := map[string]bool{}
	for _, id := range promote {
		can[id] = true
	}
	for _, p := range in.Pages {
		if can[p.ID] {
			it.Status, it.Detail = StatusOK, "This ad account can advertise your Page \""+p.Name+"\"."
			return it
		}
	}
	// Meta's list for the ad account leaves out Pages it can in fact advertise, so a missing Page is
	// judged by what the connected login may do on it.
	it.Link = l
	if tasksErr != nil {
		it.Status = StatusUnknown
		it.Detail = "Meta's list for this ad account does not name your Page, and Meta did not say what your login may do on it. A small test ad shows whether it works."
		return it
	}
	for _, p := range in.Pages {
		for _, task := range tasks[p.ID] {
			if task == "ADVERTISE" {
				it.Status = StatusInfo
				it.Detail = "Your Facebook login may advertise \"" + p.Name + "\". Meta's own list for this ad account does not name the Page yet; a small test ad confirms it works."
				return it
			}
		}
	}
	it.Status = StatusAction
	it.Detail = "The Facebook login connected to MarketFlow may not advertise your Page."
	it.Steps = []string{
		"Meta Business settings, Accounts, Pages: choose your Page, Assign people, pick the person who connected MarketFlow and turn on Ads.",
		"Accounts, Ad accounts: choose this ad account, Assign people, and give the same person Manage campaigns.",
		"In MarketFlow open Connected accounts: connect Meta again and tick this Page and this ad account.",
	}
	return it
}

func (in metaInput) pageItems(ctx context.Context, p metaPage, privacy string) []Item {
	var (
		forms                    []meta.LeadForm
		terms                    bool
		ig, wa                   string
		hasWA                    *bool
		eForms, eTerms, eIG, eWA error
	)
	c, cfg := in.Client, in.Cfg
	if p.Token == "" {
		return []Item{unread("meta.lead_form:"+p.ID, "Lead form on "+p.Name, "Meta", errors.New("the Page needs connecting again"), nil)}
	}
	together(
		func() { forms, eForms = c.LeadForms(ctx, p.Token, p.ID) },
		func() { terms, eTerms = c.LeadTerms(ctx, p.Token, p.ID) },
		func() { ig, eIG = c.PageInstagram(ctx, p.Token, p.ID) },
		func() { wa, hasWA, eWA = c.PageWhatsApp(ctx, p.Token, p.ID) },
	)
	out := []Item{in.formItem(p, forms, terms, privacy, eForms, eTerms)}

	it := Item{Key: "meta.instagram:" + p.ID, Title: "Instagram linked to " + p.Name, Status: StatusOK, Detail: "An Instagram professional account is linked, so ads can run as it."}
	l := cfg.link("meta_instagram", "Link Instagram", p.ID)
	if eIG != nil {
		it = unread(it.Key, it.Title, "Meta", eIG, l)
	} else if ig == "" {
		it.Status, it.Link, it.Detail = StatusWarning, l, "No Instagram account is linked to this Page. Link a professional account so your ads can run on Instagram as you."
	}
	out = append(out, it)

	it = Item{Key: "meta.whatsapp:" + p.ID, Title: "WhatsApp number on " + p.Name, Status: StatusOK}
	l = cfg.link("meta_whatsapp", "Link WhatsApp", p.ID)
	switch {
	case (hasWA == nil || eWA != nil) && !p.NoWhatsApp && !p.WhatsAppAt.IsZero():
		it.Detail = "A WhatsApp number is linked: Meta took an ad of yours that opens a WhatsApp chat on " + p.WhatsAppAt.Format("2 January 2006") + "."
	case hasWA == nil && p.NoWhatsApp:
		it.Status, it.Link = StatusWarning, l
		it.Detail = "Meta refused an ad that opens WhatsApp, because this Page has no WhatsApp number linked. Link it, or choose Leads or Website visits as the goal of your ads."
	case eWA != nil:
		it = unread(it.Key, it.Title, "Meta", eWA, l)
	case hasWA == nil:
		it.Status, it.Link, it.Confirm = StatusInfo, l, true
		it.Detail = "Meta does not tell MarketFlow whether a WhatsApp number is linked to this Page. Link one if you want ads that open a WhatsApp chat. MarketFlow sees it by itself with the first such ad Meta takes."
	case !*hasWA:
		it.Status, it.Link, it.Detail = StatusWarning, l, "No WhatsApp number is linked to this Page, so ads that open a WhatsApp chat cannot run."
	default:
		it.Detail = strings.TrimSpace("Ads can open a WhatsApp chat with you. " + wa)
	}
	return append(out, it)
}

func (in metaInput) formItem(p metaPage, forms []meta.LeadForm, terms bool, privacy string, eForms, eTerms error) Item {
	it := Item{Key: "meta.lead_form:" + p.ID, Title: "Lead form on " + p.Name}
	l := in.Cfg.link("meta_forms", "Open lead forms", p.ID)
	if eForms != nil {
		return unread(it.Key, it.Title, "Meta", eForms, l)
	}
	if eTerms == nil && !terms {
		it.Status, it.Link = StatusAction, in.Cfg.link("meta_terms", "Accept the terms", p.ID)
		it.Detail = "Meta says its lead ads terms are not accepted for this Page. Only an admin of the Page can accept them; it takes one tap on Meta's page. MarketFlow then makes the form."
		it.Steps = []string{
			"Open the page with the Facebook login of an admin of your Page (full control).",
			"Choose \"" + p.Name + "\" in the list and press Accept. The terms count for one Page at a time, so another Page's yes does not help this one.",
			"Come back here and press Check again. MarketFlow then makes the form.",
		}
		return it
	}
	for _, f := range forms {
		if f.Status == "ACTIVE" {
			it.Status, it.Detail = StatusOK, "The form \""+f.Name+"\" is ready for lead ads."
			return it
		}
	}
	it.Status, it.Detail = StatusWarning, "This Page has no lead form. With one, people leave their details without leaving Facebook."
	qs := make([]string, 0, len(in.Cfg.FormQuestions))
	for _, q := range in.Cfg.FormQuestions {
		qs = append(qs, strings.ToLower(words(q)))
	}
	it.Fix = &Fix{Label: "Create a form", Auto: true, Changes: []string{
		"Create a lead form on your Page \"" + p.Name + "\" that asks for: " + strings.Join(qs, ", ") + ".",
		"It also asks, without a default answer, whether you may contact them on WhatsApp.",
		"No ad is created. Meta does not let a published form be edited.",
	}, Fields: []Field{
		{Key: "name", Label: "Form name", Value: clip(in.Business+" leads", 100), Max: 100, Required: true},
		{Key: "privacy_url", Label: "Your privacy policy link", Value: privacy, Max: 500, Required: true},
	}, run: func(ctx context.Context, v map[string]string) error {
		if !httpsURL(v["privacy_url"]) {
			return badInput("the privacy policy link starts with https://")
		}
		// Meta answers a wrong link with "Invalid parameter" only, so it is opened first (owner,
		// 2026-11-25: /privay).
		if in.Web != nil && !opens(ctx, in.Web, v["privacy_url"]) {
			return badInput("the privacy policy link does not open; check its spelling")
		}
		// The thank-you screen's button: the business's website, else the site of its privacy policy.
		follow := ""
		if h := hostOf(in.Website); h != "" {
			follow = "https://" + h + "/"
		} else if u, err := url.Parse(v["privacy_url"]); err == nil && u.Host != "" {
			follow = "https://" + u.Host + "/"
		}
		_, err := in.Client.CreateLeadForm(ctx, p.Token, p.ID, meta.LeadFormInput{Name: v["name"], PrivacyURL: v["privacy_url"],
			Questions: in.Cfg.FormQuestions, AskWhatsAppConsent: true, FollowUpURL: follow})
		return err
	}}
	return in.guard(it, "pages_manage_ads")
}

// metaTag is the meta tag Meta asks a site to carry.
var metaTag = regexp.MustCompile("(?i)<meta[^>]+facebook-domain-verification")

// domainProven looks for Meta's verification code in the domain's DNS or on its home page. Meta has
// no read for the verified domains of a portfolio ("nonexisting field owned_domains", 2026-11-25).
func (in metaInput) domainProven(ctx context.Context) bool {
	host := hostOf(in.Website)
	if host == "" {
		return false
	}
	if in.TXT != nil {
		// A subdomain is covered by the code on its parent.
		for h := host; strings.Contains(h, "."); _, h, _ = strings.Cut(h, ".") {
			rows, _ := in.TXT(ctx, h)
			for _, r := range rows {
				if strings.HasPrefix(strings.ToLower(r), "facebook-domain-verification=") {
					return true
				}
			}
		}
	}
	return metaTag.MatchString(in.homePage(ctx))
}

// privacyPage is the privacy policy the website links to, "" when it links to none.
func (in metaInput) privacyPage(ctx context.Context) string {
	host := hostOf(in.Website)
	if host == "" {
		return ""
	}
	site := "https://" + host
	base, _ := url.Parse(site)
	for _, m := range anchorRE.FindAllStringSubmatch(in.homePage(ctx), 400) {
		if !strings.Contains(strings.ToLower(m[1]), "privacy") {
			continue
		}
		if ref, err := url.Parse(strings.TrimSpace(html.UnescapeString(m[1]))); err == nil {
			if u := base.ResolveReference(ref).String(); httpsURL(u) {
				return u
			}
		}
	}
	return ""
}

func (in metaInput) domainItem(bizID string, proven bool, err error) Item {
	it := Item{Key: "meta.domain", Title: "Website domain verified"}
	l := in.Cfg.link("meta_domains", "Open domains", in.ActID)
	host := hostOf(in.Website)
	switch {
	case host == "":
		it.Status, it.Detail = StatusInfo, "Your profile has no website, so there is no domain to verify."
		return it
	case in.ownHost() == "":
		it.Status, it.Detail = StatusOK, "Your page is on MarketFlow's own address, so there is no domain of yours to verify."
		return it
	case err != nil:
		return unread(it.Key, it.Title, "Meta", err, l)
	case bizID == "":
		it.Status, it.Link, it.Detail = StatusInfo, l, "This ad account is not in a Meta business portfolio, and domains are verified there."
		it.Confirm = true
		return it
	}
	if proven {
		it.Status, it.Link, it.Confirm = StatusInfo, l, true
		it.Detail = host + " carries a Meta verification code. Meta does not tell MarketFlow whether it accepted it; a green dot on the domains page means it did."
		return it
	}
	it.Status, it.Link = StatusWarning, l
	it.Detail = host + " carries no Meta verification code, so it is not verified in your business portfolio. MarketFlow cannot do this for you."
	return it
}

func hostOf(site string) string {
	if site == "" {
		return ""
	}
	if !strings.Contains(site, "://") {
		site = "https://" + site
	}
	u, err := url.Parse(site)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func (in metaInput) policyItem(ads []meta.ProblemAd, err error) Item {
	it := Item{Key: "meta.policy", Title: "Ads within Meta's policies"}
	l := in.Cfg.link("meta_ads", "Open Ads Manager", in.ActID)
	if err != nil {
		return unread(it.Key, it.Title, "Meta", err, l)
	}
	if len(ads) == 0 {
		it.Status, it.Detail = StatusOK, "Meta reports no rejected ad."
		return it
	}
	it.Status, it.Link = StatusWarning, l
	it.Detail = "Meta rejected or flagged these ads. Open one to edit it or ask for a review."
	for _, a := range ads {
		line := a.Name + ": " + strings.ToLower(words(a.Status))
		if a.Status == "DISAPPROVED" {
			it.Status = StatusAction
		}
		if len(a.Issues) > 0 && a.Issues[0].Summary != "" {
			line += " (" + clip(a.Issues[0].Summary, 160) + ")"
		}
		it.Points = append(it.Points, line)
	}
	return it
}
