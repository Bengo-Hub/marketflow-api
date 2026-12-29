package adsetup

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Sitelinks and callouts on every running Google campaign, made in MarketFlow or not (owner,
// 2026-12-28). The links are the business's own pages: its booking page, its Forever page, its
// published lead pages, the pages of its offerings and of its website; a Forever distributor's page
// opens on one product with ?product=, which gives each product its own link. Only pages on the domain
// the campaign's ads already open are used (Google refuses the others), never the page the ads
// open, and a text is never cut to fit. A lead page, an offering and a service must be about what
// the campaign sells (auto_subject.go), and a lead page shows the headline its visitors read, never
// the owner's label for it. A callout is a service name or the town, never a claim. Free, logged
// with Undo; a link the owner took out is not added again.

// Change kinds of these steps.
const (
	KindSitelinks = "google_sitelinks"
	KindCallouts  = "google_callouts"
)

// Service config keys (platform row, tenant row over it).
const (
	KeyAutoSitelinks = "ads.auto_optimise.google_sitelinks"       // on (default) or off
	KeyWantSitelinks = "ads.auto_optimise.google_sitelinks_count" // default 6, 2 to 20
	KeyWantCallouts  = "ads.auto_optimise.google_callouts_count"  // default 4, 0 to 20
)

// sitelinks brings each running campaign towards the number of sitelinks and callouts Google advises.
func (o *AutoOptimiser) sitelinks(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant, groups []google.AssetGroup, p Profile) error {
	camps, err := ads.LinkCampaigns(ctx, a.ExternalID)
	if err != nil || len(camps) == 0 {
		return err
	}
	general, published := o.generalPages(ctx, t), o.publishedPages(ctx, t)
	wantLinks := svcconfig.Int(ctx, o.H.DB, t.ID, KeyWantSitelinks, 6, 2, 20)
	wantCallouts := svcconfig.Int(ctx, o.H.DB, t.ID, KeyWantCallouts, 4, 0, 20)
	for _, c := range camps {
		out := o.takenOut(ctx, a, c.ID)
		about, texts := subject(c.FinalURLs, c.Name), []string{c.Name}
		for _, g := range groups {
			if g.CampaignID == c.ID {
				about += " " + groupSubject(g, nil)
				texts = slices.AppendSeq(texts, maps.Keys(g.Texts))
			}
		}
		named, others := productPages(actionlink.ProfileURL(o.Portal, t), t.Name, p.Offers, texts)
		pages := slices.Concat(general, named, subjectPages(t, p, published, about), others)
		if add := pickSitelinks(c, pages, out, wantLinks-len(c.Sitelinks)); len(add) > 0 {
			var points []string
			for _, l := range add {
				points = append(points, l.Text+": "+l.URL)
			}
			o.campaignExtra(ctx, a, c, KindSitelinks, len(c.Sitelinks), countOf(len(add), "sitelink"), points,
				func() ([]string, error) { return ads.AddSitelinks(ctx, a.ExternalID, c.ID, add) })
		}
		own := p
		own.Services = nil
		for _, s := range p.Services {
			if fits(t, s, about) {
				own.Services = append(own.Services, s)
			}
		}
		if add := pickCallouts(c, calloutTexts(own), out, wantCallouts-len(c.Callouts)); len(add) > 0 {
			o.campaignExtra(ctx, a, c, KindCallouts, len(c.Callouts), countOf(len(add), "callout"), add,
				func() ([]string, error) { return ads.AddCallouts(ctx, a.ExternalID, c.ID, add) })
		}
	}
	return nil
}

// campaignExtra sends one batch and logs it. The key carries how many the campaign had, so a page
// published later is added by a later run and a refused batch waits as any refused change does.
func (o *AutoOptimiser) campaignExtra(ctx context.Context, a *ent.ConnectedAccount, c google.LinkCampaign, kind string, have int, what string, points []string, send func() ([]string, error)) {
	key := kind + ":" + c.ID + ":" + strconv.Itoa(have)
	if o.settled(ctx, a, key) {
		return
	}
	ch := Change{CampaignID: c.ID, CampaignName: c.Name, Kind: kind, Key: key, Points: points,
		Title: "Added " + what + " to \"" + c.Name + "\""}
	links, err := send()
	if err != nil {
		ch.Status, ch.Error = ChangeFailed, safeErr(err)
	} else {
		ch.Status, ch.Undo = ChangeApplied, map[string]any{"campaign_assets": links}
	}
	o.log(ctx, a, ch)
}

// takenOut are the points of the campaign's sitelink and callout batches the owner undid or
// dismissed. When they cannot be read, "*" stands for everything: nothing is added.
func (o *AutoOptimiser) takenOut(ctx context.Context, a *ent.ConnectedAccount, campaignID string) map[string]bool {
	out := map[string]bool{}
	for _, kind := range []string{KindSitelinks, KindCallouts} {
		rows, err := o.H.DB.AuditLog.Query().
			Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
				payloadIs("kind", kind), payloadIs("campaign_id", campaignID)).
			Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(50).All(ctx)
		if err != nil {
			return map[string]bool{"*": true}
		}
		for _, r := range rows {
			if c := changeOf(r); c.Status == ChangeUndone || c.Status == ChangeDismissed {
				for _, p := range c.Points {
					out[p] = true
				}
			}
		}
	}
	return out
}

// generalPages are the business's pages that suit any of its campaigns, best first.
func (o *AutoOptimiser) generalPages(ctx context.Context, t *ent.Tenant) []google.Sitelink {
	var out []google.Sitelink
	if u := actionlink.BookingURL(o.Portal, t); u != "" && creative.BookingSitelinkOn(ctx, o.H.DB, t) {
		out = append(out, google.Sitelink{Text: "Book a call", URL: u, Line1: "Pick a time that suits you", Line2: "We call you at that time"})
	}
	if u := actionlink.ProfileURL(o.Portal, t); u != "" {
		out = append(out,
			google.Sitelink{Text: "See our products", URL: u, Line1: "What we offer and how to order", Line2: "Order or ask us a question"},
			google.Sitelink{Text: "Ask a question", URL: u + "?tab=support", Line1: "Send us your question", Line2: "We reply to you directly"})
	}
	return out
}

// productPages are a distributor's page opened on one product each: first the products the texts
// name, the most often named first, then the rest of the range. None without a profile page.
func productPages(profile, business string, offers []ProfileOffer, texts []string) (named, others []google.Sitelink) {
	if profile == "" {
		return nil, nil
	}
	shown := slices.DeleteFunc(slices.Clone(offers), func(f ProfileOffer) bool { return f.Hidden })
	link := func(f ProfileOffer) google.Sitelink {
		return google.Sitelink{Text: f.Name, URL: profile + "?product=" + url.QueryEscape(firstNonEmptyS(f.Code, f.Name)),
			Line1: "See what it is and how to order", Line2: "Order or ask us a question"}
	}
	first := namedOffers(business, shown, texts)
	for _, f := range first {
		named = append(named, link(f))
	}
	for _, f := range shown {
		if !slices.Contains(first, f) {
			others = append(others, link(f))
		}
	}
	return named, others
}

// ownPages are the pages the checklist offers as account-wide links: what the optimiser would add
// (book a call, products, a question) before the links found on the website. Google wants them on
// the website's own address, so a business with a website elsewhere gets only that website's.
func (h *Handler) ownPages(ctx context.Context, t *ent.Tenant, p Profile) []Page {
	if h.Auto == nil || h.Auto.Portal == "" || (p.Website != "" && hostOf(p.Website) != hostOf(h.Auto.Portal)) {
		return p.Pages
	}
	var out []Page
	for _, l := range h.Auto.generalPages(ctx, t) {
		out = append(out, Page{Title: l.Text, URL: l.URL})
	}
	return distinctPages(append(out, p.Pages...))
}

// subjectPages are the lead pages and offering pages about what the campaign sells, then the
// website's other pages (prices, contact) unless one is about another offering.
func subjectPages(t *ent.Tenant, p Profile, published []publishedPage, about string) []google.Sitelink {
	var out []google.Sitelink
	for _, f := range published {
		if f.Headline != "" && fits(t, f.Headline, about) {
			out = append(out, google.Sitelink{Text: f.Headline, URL: f.URL, Line1: "Read what you get", Line2: "Leave your number for a reply"})
		}
	}
	for _, pg := range p.Pages {
		if !fits(t, pg.Title, about) && slices.ContainsFunc(p.Services, func(s string) bool { return searchthemes.About(pg.Title, s, t.Name) }) {
			continue
		}
		out = append(out, google.Sitelink{Text: pg.Title, URL: pg.URL})
	}
	return out
}

// pickSitelinks are up to need pages the campaign can take. "*" in taken stands for everything.
func pickSitelinks(c google.LinkCampaign, pages []google.Sitelink, taken map[string]bool, need int) []google.Sitelink {
	if need <= 0 || taken["*"] {
		return nil
	}
	hosts, used := map[string]bool{}, map[string]bool{}
	for _, u := range c.FinalURLs {
		hosts[strings.TrimPrefix(hostOf(u), "www.")] = true
		used[pageKey(u)] = true
	}
	delete(hosts, "")
	for _, l := range c.Sitelinks {
		used[pageKey(l.URL)], used["text:"+strings.ToLower(l.Text)] = true, true
	}
	var out []google.Sitelink
	for _, l := range pages {
		l.Text = strings.TrimSpace(l.Text)
		if len(out) == need {
			break
		}
		if l.Text == "" || len([]rune(l.Text)) > google.MaxSitelinkText || !httpsURL(l.URL) ||
			!hosts[strings.TrimPrefix(hostOf(l.URL), "www.")] || used[pageKey(l.URL)] || used["text:"+strings.ToLower(l.Text)] ||
			taken[l.Text+": "+l.URL] {
			continue
		}
		used[pageKey(l.URL)], used["text:"+strings.ToLower(l.Text)] = true, true
		out = append(out, l)
	}
	return out
}

// pickCallouts are up to need facts the campaign does not show yet.
func pickCallouts(c google.LinkCampaign, texts []string, taken map[string]bool, need int) []string {
	if taken["*"] {
		return nil
	}
	used := map[string]bool{}
	for _, s := range c.Callouts {
		used[strings.ToLower(strings.TrimSpace(s))] = true
	}
	var out []string
	for _, s := range texts {
		low := strings.ToLower(s)
		if len(out) >= need || used[low] || taken[s] {
			continue
		}
		used[low] = true
		out = append(out, s)
	}
	return out
}

// pageKey is a page's address without tracking tags, so the same page is not linked twice.
func pageKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return raw
	}
	q := u.Query()
	for k := range q {
		if strings.HasPrefix(k, "utm_") || k == "gclid" || k == "gad_source" {
			q.Del(k)
		}
	}
	return strings.TrimPrefix(strings.ToLower(u.Host), "www.") + strings.TrimRight(u.Path, "/") + "?" + q.Encode()
}

// countOf is "1 sitelink" or "3 sitelinks".
func countOf(n int, word string) string {
	if n != 1 {
		word += "s"
	}
	return strconv.Itoa(n) + " " + word
}
