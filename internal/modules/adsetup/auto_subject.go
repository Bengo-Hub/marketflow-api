package adsetup

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
)

// What MarketFlow puts under an ad or a video must be about what that ad or video sells. A business
// can sell a till system and holiday classes for children: its newest lead page says nothing about
// the campaign at hand (owner, 2026-12-28: no mixing between business lines). A Forever distributor
// sells one range, so everything of theirs fits.

// subject is what a campaign or a video is about, in words: its names and texts, and the addresses
// its ads open.
func subject(urls []string, texts ...string) string {
	out := append([]string{}, texts...)
	for _, raw := range urls {
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil {
			out = append(out, strings.ReplaceAll(u.Host, ".", " "), u.Path)
		}
	}
	return strings.Join(out, " ")
}

// groupSubject is what an asset group advertises: its campaign, its name, its texts and its pages.
func groupSubject(g google.AssetGroup, urls []string) string {
	texts := []string{g.CampaignName, g.Name}
	for s := range g.Texts {
		texts = append(texts, s)
	}
	return subject(urls, texts...)
}

// fits reports a page or a fact of the business that is about the same thing.
func fits(t *ent.Tenant, text, about string) bool {
	return actionlink.Forever(t) || searchthemes.About(text, about, t.Name)
}

// publishedPage is one published lead page. Headline is what visitors read on it; Name is the
// owner's own label ("Ad: Video ad: POS System") and is never shown to anyone.
type publishedPage struct{ Headline, Name, URL string }

// about is the text that says what the page is about.
func (p publishedPage) about() string {
	return firstNonEmptyS(p.Headline, strings.TrimPrefix(p.Name, "Ad: "))
}

// publishedPages are the business's published lead pages, newest first.
func (o *AutoOptimiser) publishedPages(ctx context.Context, t *ent.Tenant) []publishedPage {
	portal := strings.TrimRight(o.Portal, "/")
	if portal == "" {
		return nil
	}
	rows, err := o.H.DB.Funnel.Query().Where(funnel.TenantID(t.ID), funnel.StatusEQ("published")).
		Order(ent.Desc(funnel.FieldUpdatedAt)).Limit(50).All(ctx)
	if err != nil {
		return nil
	}
	var out []publishedPage
	for _, f := range rows {
		if f.Slug == "" {
			continue
		}
		h, _ := f.Metadata["headline"].(string)
		out = append(out, publishedPage{Headline: strings.TrimSpace(h), Name: f.Name, URL: portal + "/f/" + url.PathEscape(f.Slug)})
	}
	return out
}

// opensOurPage reports a text that links to a page MarketFlow serves for the business: a lead page,
// a profile, the booking page or a short link to one of them.
func (o *AutoOptimiser) opensOurPage(text string) bool {
	portal := strings.ToLower(strings.TrimRight(o.Portal, "/"))
	low := strings.ToLower(text)
	return portal != "" && slices.ContainsFunc([]string{"/f/", "/p/", "/book/", "/s/"}, func(kind string) bool { return strings.Contains(low, portal+kind) })
}

// ownPage is the first link that already opens one of those pages.
func (o *AutoOptimiser) ownPage(links []string) string {
	if i := slices.IndexFunc(links, o.opensOurPage); i >= 0 {
		return links[i]
	}
	return ""
}
