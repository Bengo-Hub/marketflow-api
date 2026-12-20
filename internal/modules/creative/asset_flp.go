package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Forever Living pictures for FLP distributors (owner, 2026-12-03, plan item 35 phase 2). An FLP
// ad's offering is a product of the official catalogue (flp.OfficialProductCatalog), so its
// official photo is read once from a verified Forever site and kept at platform scope: every
// distributor inherits it, no tenant gets a copy. The distributor's own MarketFlow page (/p) and
// Forever shop page are read like a website, so pictures on them are offered too.

// AssetFromOfficial is an official product photo from a verified Forever site.
const AssetFromOfficial = "official"

// officialLabel is the plain words an official photo's tile carries.
const officialLabel = "Official Forever photo"

// Platform settings (svcconfig, platform row only).
const (
	// FLPOfficialSitesKey is {"domains": [...], "pages": [...]}: the official Forever domains a
	// photo may come from (a subdomain counts) and the pages read for product photos.
	FLPOfficialSitesKey = "flp.official_sites"
	// FLPOfficialPhotosKey is the photos found, by catalogue item code:
	// {"015": {"url": ..., "page": ..., "alt": ..., "read_at": ...}}.
	FLPOfficialPhotosKey = "flp.official_product_photos"
)

// DefaultFLPOfficialSites is used while the platform sets none. Only Forever's own domain is
// trusted; the pages are its home and the Kenyan shop entry.
const DefaultFLPOfficialSites = `{"domains":["foreverliving.com"],"pages":["https://www.foreverliving.com/","https://shop.foreverliving.com/retail/entry/Shop.do?store=KEN&language=en"]}`

// officialSites is the allow-list and the pages read.
type officialSites struct {
	Domains []string `json:"domains"`
	Pages   []string `json:"pages"`
}

// officialPhoto is one stored official product photo.
type officialPhoto struct {
	URL    string `json:"url"`
	Page   string `json:"page,omitempty"`
	Alt    string `json:"alt,omitempty"`
	ReadAt string `json:"read_at,omitempty"`
}

func readOfficialSites(ctx context.Context, db *ent.Client) officialSites {
	var s officialSites
	_ = json.Unmarshal([]byte(DefaultFLPOfficialSites), &s)
	if raw := svcconfig.Value(ctx, db, uuid.Nil, FLPOfficialSitesKey); raw != "" {
		var c officialSites
		if json.Unmarshal([]byte(raw), &c) == nil {
			if len(c.Domains) > 0 {
				s.Domains = c.Domains
			}
			if len(c.Pages) > 0 {
				s.Pages = c.Pages
			}
		}
	}
	return s
}

// allowedHost reports whether a link is https on one of the official domains or a subdomain.
func allowedHost(link string, domains []string) bool {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	for _, d := range domains {
		d = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "."))
		if d != "" && (h == d || strings.HasSuffix(h, "."+d)) {
			return true
		}
	}
	return false
}

// productTerms are the words of a catalogue product's name that tell it apart ("Forever" says
// nothing: almost every product carries it).
func productTerms(name string) []string {
	var out []string
	for _, t := range offeringTerms(name) {
		if t != "forever" && t != "forev" {
			out = append(out, t)
		}
	}
	return out
}

// hasAllTerms reports whether text carries every term as a word of its own. Synonyms do not count
// here: a product's photo must name the product.
func hasAllTerms(terms []string, text string) bool {
	has := map[string]bool{}
	for _, w := range fitWords(text) {
		has[w] = true
	}
	for _, t := range terms {
		if !has[t] {
			return false
		}
	}
	return len(terms) > 0
}

// officialText is what a picture says of itself: its description and file name. The page address
// is left out, since every picture on a product's page would otherwise carry that product's name.
func officialText(pk brandimages.Pick) string {
	return pickText(brandimages.Pick{URL: pk.URL, Alt: pk.Alt})
}

// matchProductPhotos picks, for each catalogue product, the picture whose description or file name
// carries every distinguishing word of its name; a name with one such word ("Forever Daily") must
// also carry "Forever". On a tie the first found wins.
func matchProductPhotos(products []flp.Product, picks []brandimages.Pick, domains []string, now time.Time) map[string]officialPhoto {
	out := map[string]officialPhoto{}
	for _, p := range products {
		terms := productTerms(p.Name)
		if len(terms) == 0 {
			continue
		}
		if len(terms) == 1 && len(offeringTerms(p.Name)) > 1 {
			terms = offeringTerms(p.Name)
		}
		for _, pk := range picks {
			if !allowedHost(pk.URL, domains) {
				continue
			}
			if hasAllTerms(terms, officialText(pk)) {
				out[p.ItemCode] = officialPhoto{URL: pk.URL, Page: pk.Page, Alt: pk.Alt, ReadAt: now.UTC().Format(time.RFC3339)}
				break
			}
		}
	}
	return out
}

// catalogueProduct finds the official catalogue product an offering is: by its item code when the
// snapshot has one, else by name (the same distinguishing words, nothing more).
func catalogueProduct(offering map[string]any) (flp.Product, bool) {
	for _, k := range []string{"flp_item_code", "item_code"} {
		if code := strings.TrimSpace(str(offering[k])); code != "" {
			for _, p := range flp.OfficialProductCatalog {
				if p.ItemCode == code {
					return p, true
				}
			}
		}
	}
	name := strings.TrimSpace(str(offering["name"]))
	if name == "" {
		return flp.Product{}, false
	}
	offered := productTerms(name)
	for _, p := range flp.OfficialProductCatalog {
		terms := productTerms(p.Name)
		if len(terms) == len(offered) && hasAllTerms(terms, name) {
			return p, true
		}
	}
	return flp.Product{}, false
}

// officialPhotos is the official photo of an FLP tenant's offering, as a ready candidate.
func (f *AssetFinder) officialPhotos(ctx context.Context, t *ent.Tenant, offering map[string]any) []AssetCandidate {
	if t == nil || !strings.EqualFold(t.BusinessType, "flp") {
		return nil
	}
	p, ok := catalogueProduct(offering)
	if !ok {
		return nil
	}
	var photos map[string]officialPhoto
	if raw := svcconfig.Value(ctx, f.db, uuid.Nil, FLPOfficialPhotosKey); raw == "" || json.Unmarshal([]byte(raw), &photos) != nil {
		return nil
	}
	ph, ok := photos[p.ItemCode]
	if !ok || !httpURL(ph.URL) {
		return nil
	}
	return []AssetCandidate{{URL: ph.URL, Source: AssetFromOfficial, From: officialLabel, text: p.Name + " " + ph.Alt}}
}

// flpPages are an FLP distributor's own pages read for pictures: the MarketFlow profile page and
// the Forever shop page with their distributor ID.
func flpPages(t *ent.Tenant) []string {
	if t == nil || !strings.EqualFold(t.BusinessType, "flp") {
		return nil
	}
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	b, ok := flp.ForTenant(t.Slug, deref(t.FboDistribID), deref(t.FlpStoreCode), deref(t.FlpLanguage), deref(t.Country))
	if !ok {
		return nil
	}
	return []string{b.ProfileURL(), b.ShopURL()}
}

// OfficialPhotoRefresher reads the official Forever pages and keeps the product photos found at
// platform scope. It runs only when the platform owner asks; it never runs per tenant.
type OfficialPhotoRefresher struct {
	DB       *ent.Client
	Pictures PictureReader
	Logger   *zap.Logger
}

// OfficialPhotoResult is what one refresh found.
type OfficialPhotoResult struct {
	Pages    int `json:"pages"`
	Pictures int `json:"pictures"`
	Matched  int `json:"matched"`
	Products int `json:"products"`
	// Kept is how many product photos are stored now (earlier finds are kept when a page fails).
	Kept int `json:"kept"`
}

// Refresh reads the pages and stores the matches over the earlier ones.
func (r *OfficialPhotoRefresher) Refresh(ctx context.Context) (OfficialPhotoResult, error) {
	sites := readOfficialSites(ctx, r.DB)
	var pages []string
	for _, p := range sites.Pages {
		if allowedHost(p, sites.Domains) {
			pages = append(pages, p)
		}
	}
	res := OfficialPhotoResult{Pages: len(pages), Products: len(flp.OfficialProductCatalog)}
	if len(pages) == 0 || r.Pictures == nil {
		return res, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	picks, err := r.Pictures.ReadPictures(ctx, uuid.Nil, pages, true)
	if err != nil && len(picks) == 0 {
		return res, err
	}
	res.Pictures = len(picks)
	found := matchProductPhotos(flp.OfficialProductCatalog, picks, sites.Domains, time.Now())
	res.Matched = len(found)
	kept := map[string]officialPhoto{}
	if raw := svcconfig.Value(ctx, r.DB, uuid.Nil, FLPOfficialPhotosKey); raw != "" {
		_ = json.Unmarshal([]byte(raw), &kept)
	}
	for k, v := range found {
		kept[k] = v
	}
	res.Kept = len(kept)
	data, _ := json.Marshal(kept)
	if err := svcconfig.SetPlatform(ctx, r.DB, FLPOfficialPhotosKey, string(data),
		"Official Forever product photos by catalogue item code, read from the verified Forever sites (flp.official_sites)"); err != nil {
		return res, err
	}
	return res, nil
}

// ServeHTTP handles POST /api/v1/admin/flp/official-photos/refresh (platform owner).
// @Summary Read the official Forever product photos again
// @Tags Admin
// @Produce json
// @Success 200 {object} OfficialPhotoResult
// @Security bearerAuth
// @Router /admin/flp/official-photos/refresh [post]
func (r *OfficialPhotoRefresher) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	httpapi.AllowLongWork(w, 10*time.Minute) // reads several Forever pages, longer than WRITE_TIMEOUT
	res, err := r.Refresh(req.Context())
	if err != nil {
		if r.Logger != nil {
			r.Logger.Warn("official Forever photos not read", zap.Error(err))
		}
		httpapi.Error(w, http.StatusBadGateway, "sites_unreadable", "the Forever pages could not be read just now", map[string]any{"result": res})
		return
	}
	httpapi.JSON(w, http.StatusOK, res)
}
