package creative

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Pictures for posters and videos are gathered for the owner (owner, 2026-12-03: no owner ever
// pastes photo links), the way Google's Performance Max builds an asset group from the final URL,
// the advertiser's earlier assets and its product feed. The Studio's picture picker shows what is
// found here, the best few already ticked; the owner only removes or adds.
//
// The order is the order of trust: the offering's own photos, pictures on the offering's own page,
// pictures on the business's website or storefront, the business's own recent pictures on its
// connected Facebook Page and Instagram account (asset_social.go), then the stored brand pictures.
// TikTok covers and Google Business Profile photos are not gathered: the TikTok connection has no
// video.list scope and there is no Google Business Profile integration (plan item 35).

// Where a picture candidate came from, in the order they are offered.
const (
	AssetFromOffering     = "offering"      // the offering's photo_urls (catalogue, promotion)
	AssetFromOfferingPage = "offering_page" // a picture on the offering's own web page
	AssetFromWebsite      = "website"       // a picture on the business's website or storefront
	AssetFromBrand        = "brand"         // a stored brand picture (uploaded or linked before)
)

// AssetSourcesNotGathered are sources the picker does not read yet, for the response and the docs.
var AssetSourcesNotGathered = []string{"tiktok", "google_business_profile"}

// AssetCandidatesKey is the svcconfig object that tunes the gathering, platform row with a
// tenant's fields over it: {"max": 24, "preselect": 4, "cache_hours": 12, "retry_minutes": 15,
// "read_seconds": 12, "social_max": 24, "social_cache_minutes": 60}.
const AssetCandidatesKey = "creative.asset_candidates"

// assetRules are the gathering limits after svcconfig and the fallbacks below.
type assetRules struct {
	Max       int           // most candidates returned
	Preselect int           // how many of the best are ticked at first
	CacheFor  time.Duration // how long a brief's page reads are kept
	RetryFor  time.Duration // how long a brief waits before reading pages that failed again
	Read      time.Duration // the whole page reading budget of one request
	Social    int           // most Facebook and Instagram pictures read (0 turns them off)
	SocialFor time.Duration // how long a tenant's social pictures are kept
}

var defaultAssetRules = assetRules{Max: 24, Preselect: 4, CacheFor: 12 * time.Hour, RetryFor: 15 * time.Minute, Read: 12 * time.Second,
	Social: 24, SocialFor: time.Hour}

func assetRulesFrom(obj map[string]any) assetRules {
	r := defaultAssetRules
	r.Max = intIn(obj["max"], 1, 60, r.Max)
	r.Preselect = intIn(obj["preselect"], 0, maxAdPhotos, r.Preselect)
	r.CacheFor = time.Duration(intIn(obj["cache_hours"], 1, 168, int(r.CacheFor/time.Hour))) * time.Hour
	r.RetryFor = time.Duration(intIn(obj["retry_minutes"], 1, 1440, int(r.RetryFor/time.Minute))) * time.Minute
	r.Read = time.Duration(intIn(obj["read_seconds"], 3, 40, int(r.Read/time.Second))) * time.Second
	r.Social = intIn(obj["social_max"], 0, 60, r.Social)
	r.SocialFor = time.Duration(intIn(obj["social_cache_minutes"], 5, 1440, int(r.SocialFor/time.Minute))) * time.Minute
	if r.Preselect > r.Max {
		r.Preselect = r.Max
	}
	return r
}

// intIn reads a JSON number within [lo, hi], else fallback.
func intIn(v any, lo, hi, fallback int) int {
	f, ok := v.(float64)
	if !ok || f < float64(lo) || f > float64(hi) {
		return fallback
	}
	return int(f)
}

// AssetCandidate is one picture the owner can use in a poster or video.
type AssetCandidate struct {
	URL    string `json:"url"`
	Source string `json:"source"`
	// From says where it was found, in plain words ("Products page, hero"), when known.
	From string `json:"from,omitempty"`
	// BrandImageID is set for a stored brand picture; its URL is a short-lived link.
	BrandImageID string `json:"brand_image_id,omitempty"`
	Preselected  bool   `json:"preselected"`
	// Fits is true when what is known of the picture (description, file name, page) matches the
	// ad's offering; pictures that fit come first and only they are ticked.
	Fits bool `json:"fits"`
	// Credit is a stock photo's photographer, provider and licence, shown on its tile.
	Credit *StockCredit `json:"credit,omitempty"`
	// StockID is a stock photo's provider id ("pexels:123").
	StockID string `json:"stock_id,omitempty"`
	// Kind is "clip" for a video clip (it goes to a video ad's footage_urls); empty is a picture.
	Kind string `json:"kind,omitempty"`
	// DurationS is a clip's length in seconds, when known.
	DurationS float64 `json:"duration_s,omitempty"`
	// text is what the fit is judged on; never sent.
	text string
	// pinned is a fit score fixed by the source (a pool item that shows the ad's own product,
	// resource_pool.go); 0 lets the words decide. Never sent.
	pinned int
}

// AssetCandidates is the picker's answer.
type AssetCandidates struct {
	Candidates []AssetCandidate `json:"candidates"`
	Max        int              `json:"max"`
	Preselect  int              `json:"preselect"`
	// Limits are how many photos and clips each kind of ad takes.
	Limits map[string]int `json:"limits"`
	// Notes are plain sentences for the owner: a page that could not be read, no website yet.
	Notes []string `json:"notes,omitempty"`
	// CanFindMore is true when "Find more pictures" has a website or offering page to read.
	CanFindMore bool `json:"can_find_more"`
	// NotGathered lists sources the picker does not read yet.
	NotGathered []string `json:"not_gathered"`
	// Found says what "Find more pictures" stored, after that action only.
	Found *int `json:"found,omitempty"`
	// CanMakeWithAI is true when "Make pictures with AI" can run on this server (asset_ai.go).
	CanMakeWithAI bool `json:"can_make_with_ai"`
	// CanFindStock is true when free stock photos are searched before any picture is made with AI
	// (a Pexels or Unsplash key is set).
	CanFindStock bool `json:"can_find_stock"`
	// AINeed is how many pictures each kind of ad (poster, video) still needs: its photo limit
	// minus the pictures that fit. "Make pictures with AI" makes at most that many.
	AINeed map[string]int `json:"ai_need,omitempty"`
	// AIJob is the brief's latest "Make pictures with AI" job, when there is one.
	AIJob *AIPictureJob `json:"ai_job,omitempty"`
	// Remixes are ready styles from the business's resource pools a video ad may follow
	// (resource_pool.go); the one made for the ad's own product is preselected.
	Remixes []PoolRemix `json:"remixes,omitempty"`
	// Shared are the platform's shared pool items (a phone with M-Pesa open), offered when the owner
	// changes one scene (scene_change.go), whatever the offering.
	Shared []AssetCandidate `json:"shared,omitempty"`
}

// PictureReader is what the finder needs from brandimages.Service.
type PictureReader interface {
	SiteAddresses(ctx context.Context, tenantID uuid.UUID) ([]string, error)
	ReadPictures(ctx context.Context, tenantID uuid.UUID, pages []string, inner bool) ([]brandimages.Pick, error)
	ImportFromPages(ctx context.Context, tenantID uuid.UUID, first []string) (brandimages.ImportResult, error)
}

// AssetFinder gathers a brief's picture candidates.
type AssetFinder struct {
	db       *ent.Client
	pictures PictureReader
	// links signs brand picture keys for the portal (brandimages.Config.ListLinkTTL).
	links  func(tenantID uuid.UUID, keys []string) []string
	cache  *sharedcache.Aside
	logger *zap.Logger
	// offerings finds an ad's offering again when its snapshot has no photos or page (briefs made
	// before the website gave a course its cover photo and page). Nil skips it.
	offerings *Offerings
	// ai makes pictures with AI (asset_ai.go); nil leaves "Make pictures with AI" off.
	ai *AIPictureMaker
	// social reads the connected Facebook Page's and Instagram account's pictures with tokens
	// opened by socialKeys (asset_social.go); nil skips them.
	social     SocialReader
	socialKeys Decrypter
}

// WithOfferings lets the finder look an offering up again for its photos and page.
func (f *AssetFinder) WithOfferings(o *Offerings) *AssetFinder {
	f.offerings = o
	return f
}

// freshOffering returns the offering's photos and page from the catalogue when the brief's
// snapshot has neither, matched by source and id. Any failure keeps the snapshot as it is.
func (f *AssetFinder) freshOffering(ctx context.Context, tenantID uuid.UUID, snap map[string]any, photos []string, page string) ([]string, string) {
	if f.offerings == nil || len(photos) > 0 || page != "" {
		return photos, page
	}
	src, id, name := str(snap["source"]), str(snap["source_id"]), str(snap["name"])
	if src == "" || id == "" || name == "" {
		return photos, page
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	list, err := f.offerings.Search(ctx, tenantID, name, 10)
	if err != nil {
		return photos, page
	}
	for _, o := range list {
		if o.Source == src && o.SourceID == id {
			return o.PhotoURLs, httpLink(o.URL)
		}
	}
	return photos, page
}

// NewAssetFinder builds the finder; pictures, links and cache may be nil (that source is skipped,
// or nothing is cached).
func NewAssetFinder(db *ent.Client, pictures PictureReader, links func(uuid.UUID, []string) []string, cache *sharedcache.Aside, logger *zap.Logger) *AssetFinder {
	return &AssetFinder{db: db, pictures: pictures, links: links, cache: cache, logger: logger.Named("creative.assets")}
}

// pageReads is what is cached per brief: the pictures read from web pages, the slow part.
type pageReads struct {
	OfferingPage []brandimages.Pick `json:"offering_page"`
	Website      []brandimages.Pick `json:"website"`
	Notes        []string           `json:"notes,omitempty"`
	HasSite      bool               `json:"has_site"`
	// Official are an FLP offering's official product photos and Stock the stock photos kept for
	// the brief; both are read from settings and the brief, never cached with the page reads.
	Official []AssetCandidate `json:"-"`
	// Pool are the business's resource pool items (its own and, for FLP, the shared Forever pool).
	Pool  []AssetCandidate `json:"-"`
	Stock []StockPhoto     `json:"-"`
	// Social are the business's own Facebook and Instagram pictures, cached per tenant apart.
	Social []socialPic `json:"-"`
}

// brandPic is a stored brand picture offered to the picker.
type brandPic struct {
	ID, Key, Source, From string
	// MadeBy is brandimages.MadeByAI for a picture made with AI, else "".
	MadeBy string
	// LinkedID is the provider id of a kept Facebook, Instagram or stock picture (asset_keep.go).
	LinkedID string
	// Text is what is known of what it shows (file name, caption, tags, page), for the fit.
	Text string
}

func assetCacheKey(briefID uuid.UUID, offeringURL string) string {
	h := sha256.Sum256([]byte(offeringURL))
	return sharedcache.Key("marketflow", "asset-candidates", briefID.String(), hex.EncodeToString(h[:6]))
}

// Candidates gathers the brief's pictures. Page reads are cached per brief; a page that fails is
// noted and tried again only after the retry wait, never in a loop.
func (f *AssetFinder) Candidates(ctx context.Context, tenantID, briefID uuid.UUID) (AssetCandidates, error) {
	b, err := f.db.CreativeBrief.Query().Where(creativebrief.ID(briefID), creativebrief.TenantID(tenantID)).Only(ctx)
	if err != nil {
		return AssetCandidates{}, err
	}
	t, err := f.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return AssetCandidates{}, err
	}
	rules := assetRulesFrom(svcconfig.Object(ctx, f.db, tenantID, AssetCandidatesKey))
	photos, offeringURL := f.freshOffering(ctx, tenantID, b.Offering, strs(b.Offering["photo_urls"]), httpLink(str(b.Offering["url"])))
	reads, err := sharedcache.GetOrSetTTL(ctx, f.cache, assetCacheKey(briefID, offeringURL),
		func(ctx context.Context) (pageReads, time.Duration, error) {
			r := f.readPages(ctx, tenantID, offeringURL, rules.Read, flpPages(t)...)
			return r, readsTTL(r, rules), nil
		})
	if err != nil {
		reads = pageReads{}
	}
	reads.Stock = readStock(b.Metadata)
	reads.Official = f.officialPhotos(ctx, t, b.Offering)
	reads.Pool = f.poolCandidates(ctx, t, b.Offering)
	reads.Social = f.socialPictures(ctx, t, rules)
	brand := f.brandPictures(t.Metadata, tenantID)
	out := assembleFor(photos, reads, brand, rules, func(keys []string) []string {
		if f.links == nil {
			return nil
		}
		return f.links(tenantID, keys)
	}, str(b.Offering["name"]), str(b.Offering["description"]))
	out.CanFindMore = f.pictures != nil && (reads.HasSite || offeringURL != "")
	out.CanMakeWithAI = f.ai != nil
	out.CanFindStock = f.hasStock()
	if f.ai != nil {
		out.AIJob = readAIJob(b.Metadata, f.ai.nowFn())
	}
	markJobPictures(&out)
	out.AINeed = aiNeed(out)
	out.Remixes = poolRemixes(poolsFor(ctx, f.db, t), b.Offering)
	return out, nil
}

// markJobPictures ticks the pictures the latest AI job made: they were made for this ad.
func markJobPictures(out *AssetCandidates) {
	if out.AIJob == nil || len(out.AIJob.ImageIDs)+len(out.AIJob.StockIDs) == 0 {
		return
	}
	made := map[string]bool{}
	for _, id := range append(append([]string{}, out.AIJob.ImageIDs...), out.AIJob.StockIDs...) {
		made[id] = true
	}
	for i := range out.Candidates {
		c := &out.Candidates[i]
		if (c.BrandImageID != "" && made[c.BrandImageID]) || (c.StockID != "" && made[c.StockID]) {
			c.Fits, c.Preselected = true, true
		}
	}
}

// FindMore runs the website import once for the offering's own page and the business's website
// (the pictures found are stored as brand pictures, as the onboarding import does), forgets the
// brief's cached reads and gathers again. It never repeats the import by itself.
func (f *AssetFinder) FindMore(ctx context.Context, tenantID, briefID uuid.UUID) (AssetCandidates, error) {
	b, err := f.db.CreativeBrief.Query().Where(creativebrief.ID(briefID), creativebrief.TenantID(tenantID)).Only(ctx)
	if err != nil {
		return AssetCandidates{}, err
	}
	_, offeringURL := f.freshOffering(ctx, tenantID, b.Offering, strs(b.Offering["photo_urls"]), httpLink(str(b.Offering["url"])))
	var note string
	added := 0
	if f.pictures == nil {
		note = "Pictures cannot be fetched from websites right now."
	} else {
		var first []string
		if offeringURL != "" {
			first = []string{offeringURL}
		}
		res, err := f.pictures.ImportFromPages(ctx, tenantID, first)
		added = len(res.Added)
		switch {
		case errors.Is(err, brandimages.ErrNoSite):
			note = "Add your website or shop link in Settings, then we can bring its pictures here."
		case errors.Is(err, brandimages.ErrSiteUnreadable):
			note = "Your website could not be read just now. Try again later or upload pictures from your phone."
		case errors.Is(err, brandimages.ErrUnavailable):
			note = "Picture storage is not available right now. Try again later."
		case err != nil:
			return AssetCandidates{}, err
		case added == 0:
			note = "No new pictures were found on your website."
		}
	}
	if f.cache != nil {
		f.cache.Invalidate(ctx, assetCacheKey(briefID, offeringURL))
		// The social pictures are read again too ("Find more pictures" pulls the social media).
		f.cache.Invalidate(ctx, socialCacheKey(tenantID))
	}
	out, err := f.Candidates(ctx, tenantID, briefID)
	if err != nil {
		return out, err
	}
	if note != "" {
		out.Notes = append(out.Notes, note)
	}
	out.Found = &added
	return out, nil
}

// readsTTL is how long a brief's page reads are kept: the full time when every page was read, the
// short retry wait when one failed, so a site that is down is asked again later, never at once.
func readsTTL(r pageReads, rules assetRules) time.Duration {
	if len(r.Notes) > 0 {
		return rules.RetryFor
	}
	return rules.CacheFor
}

// readPages reads the offering's own page, then the business's website and storefront, within
// budget. own are further pages of the business read with its website (an FLP distributor's /p
// page and Forever shop page). A failure becomes a note; nothing is retried here beyond the
// reader's own bounded tries.
func (f *AssetFinder) readPages(ctx context.Context, tenantID uuid.UUID, offeringURL string, budget time.Duration, own ...string) pageReads {
	var out pageReads
	if f.pictures == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if offeringURL != "" {
		picks, err := f.pictures.ReadPictures(ctx, tenantID, []string{offeringURL}, false)
		if err != nil {
			out.Notes = append(out.Notes, "The product's own page could not be read just now.")
			f.logger.Info("offering page not read", zap.String("url", offeringURL), zap.Error(err))
		}
		out.OfferingPage = picks
	}
	sites, err := f.pictures.SiteAddresses(ctx, tenantID)
	if err != nil && !errors.Is(err, brandimages.ErrNoSite) {
		f.logger.Warn("website addresses not read", zap.Error(err))
	}
	seen := map[string]bool{}
	for _, s := range sites {
		seen[s] = true
	}
	for _, s := range own {
		if s != "" && !seen[s] {
			seen[s] = true
			sites = append(sites, s)
		}
	}
	if len(sites) == 0 {
		return out
	}
	out.HasSite = true
	picks, err := f.pictures.ReadPictures(ctx, tenantID, sites, true)
	if err != nil {
		out.Notes = append(out.Notes, "Your website could not be read just now.")
		f.logger.Info("website not read", zap.Strings("sites", sites), zap.Error(err))
	}
	out.Website = picks
	return out
}

// brandPictures are the tenant's stored photos that may appear in an ad: never a logo, a
// screenshot, a picture kept as a person's consent for the presenter or a picture Google made
// (those join only on plans that share them). Pictures made with AI are offered, marked so.
func (f *AssetFinder) brandPictures(meta map[string]any, tenantID uuid.UUID) []brandPic {
	faces := brandimages.FaceImages(meta)
	var out []brandPic
	for _, img := range brandimages.OfKind(meta, tenantID, brandimages.KindPhoto) {
		if brandimages.NeverFrame(img) || faces[img.ID] || (img.MadeBy != "" && img.MadeBy != brandimages.MadeByAI) {
			continue
		}
		from := brandimages.FromLabel(img.Page, img.Section)
		if img.MadeBy == brandimages.MadeByAI {
			from = aiPictureLabel
		}
		if l := linkedLabel(img); l != "" {
			from = l
		}
		out = append(out, brandPic{ID: img.ID, Key: img.Key, Source: img.Source, From: from, MadeBy: img.MadeBy, LinkedID: img.LinkedID,
			Text: strings.Join(append([]string{img.Name, img.Caption, img.Page, img.Section}, img.Tags...), " ")})
	}
	return out
}

// assembleCandidates puts the sources in order, drops repeats and caps the list. A website
// picture already stored as a brand picture is offered once, at the website's place, as the
// stored copy (it does not depend on the website staying up).
func assembleCandidates(offering []string, reads pageReads, brand []brandPic, rules assetRules, sign func([]string) []string) AssetCandidates {
	return assembleFor(offering, reads, brand, rules, sign, "", "")
}

// assembleFor is assembleCandidates for one offering: with a name, website and brand pictures
// are ranked by how well they fit it (fit.go) and only fitting ones are ticked.
func assembleFor(offering []string, reads pageReads, brand []brandPic, rules assetRules, sign func([]string) []string, name, desc string) AssetCandidates {
	terms := offeringTerms(name + " " + desc)
	gather := rules.Max
	if len(terms) > 0 {
		gather = rules.Max * 3 // a fitting picture far down a site is still found, then the list is cut
	}
	out := AssetCandidates{Candidates: []AssetCandidate{}, Max: rules.Max, Preselect: rules.Preselect,
		Limits:      map[string]int{"video_photos": maxAdPhotos, "video_clips": maxAdFootage, "poster_photos": maxPhotos},
		Notes:       reads.Notes,
		NotGathered: AssetSourcesNotGathered}
	stored := map[string]brandPic{} // website address -> stored copy
	for _, p := range brand {
		if p.Source != "" {
			stored[sameLink(p.Source)] = p
		}
	}
	// A Facebook, Instagram or stock picture kept when an ad used it is offered once, at its
	// source's place, as the stored copy (asset_keep.go).
	linked := map[string]brandPic{} // provider id -> stored copy
	for _, p := range brand {
		if p.LinkedID != "" {
			linked[p.LinkedID] = p
		}
	}
	// Brand keys are signed together, once.
	var keys []string
	for _, p := range brand {
		keys = append(keys, p.Key)
	}
	signed := map[string]string{}
	if len(keys) > 0 && sign != nil {
		links := sign(keys)
		if len(links) == len(keys) {
			for i, k := range keys {
				signed[k] = links[i]
			}
		}
	}
	seen := map[string]bool{}
	usedBrand := map[string]bool{}
	add := func(c AssetCandidate) {
		if len(out.Candidates) >= gather || c.URL == "" {
			return
		}
		id := sameLink(c.URL)
		if c.BrandImageID != "" {
			id = "brand:" + c.BrandImageID
		}
		if seen[id] {
			return
		}
		seen[id] = true
		out.Candidates = append(out.Candidates, c)
	}
	addPick := func(p brandimages.Pick, source string) {
		if s, ok := stored[sameLink(p.URL)]; ok {
			if link := signed[s.Key]; link != "" && !usedBrand[s.ID] {
				usedBrand[s.ID] = true
				add(AssetCandidate{URL: link, Source: source, From: brandimages.FromLabel(p.Page, p.Section), BrandImageID: s.ID,
					text: pickText(p) + " " + s.Text})
			}
			return
		}
		add(AssetCandidate{URL: p.URL, Source: source, From: brandimages.FromLabel(p.Page, p.Section), text: pickText(p)})
	}
	for _, u := range offering {
		if httpLink(u) != "" {
			add(AssetCandidate{URL: u, Source: AssetFromOffering, From: "Product photo"})
		}
	}
	for _, c := range reads.Official {
		add(c)
	}
	for _, c := range reads.Pool {
		add(c)
	}
	for _, p := range reads.OfferingPage {
		addPick(p, AssetFromOfferingPage)
	}
	// Stock photos found for this ad: free, licensed, credited on the tile.
	// keptCopy offers the stored copy of a linked picture in its place, when there is one.
	keptCopy := func(c AssetCandidate, id string) AssetCandidate {
		if s, ok := linked[id]; ok && id != "" && !usedBrand[s.ID] {
			if link := signed[s.Key]; link != "" {
				usedBrand[s.ID] = true
				c.URL, c.BrandImageID = link, s.ID
			}
		}
		return c
	}
	for _, p := range reads.Stock {
		add(keptCopy(AssetCandidate{URL: p.URL, Source: AssetFromStock, From: stockLabel, StockID: p.ID, text: p.Alt + " " + p.Query,
			Credit: &StockCredit{Photographer: p.Photographer, PhotographerURL: p.PhotographerURL, Provider: p.Provider,
				PageURL: p.PageURL, Licence: p.Licence, LicenceURL: p.LicenceURL}}, p.ID))
	}
	// Pictures made with AI come next: they were made for an ad's offering, never from a website.
	for _, p := range brand {
		if p.MadeBy != brandimages.MadeByAI || usedBrand[p.ID] {
			continue
		}
		if link := signed[p.Key]; link != "" {
			usedBrand[p.ID] = true
			add(AssetCandidate{URL: link, Source: AssetFromAI, From: aiPictureLabel, BrandImageID: p.ID, text: p.Text})
		}
	}
	for _, p := range reads.Website {
		addPick(p, AssetFromWebsite)
	}
	// The business's own recent Facebook and Instagram pictures, judged on their captions.
	for _, p := range reads.Social {
		add(keptCopy(socialCandidate(p), socialSourceID(p.URL)))
	}
	for _, p := range brand {
		if usedBrand[p.ID] {
			continue
		}
		if link := signed[p.Key]; link != "" {
			usedBrand[p.ID] = true
			add(AssetCandidate{URL: link, Source: AssetFromBrand, From: p.From, BrandImageID: p.ID, text: p.Text})
		}
	}
	if len(terms) == 0 {
		for i := range out.Candidates {
			c := &out.Candidates[i]
			c.Preselected = i < rules.Preselect
			// With no offering words to judge by, only the offering's own and AI-made pictures fit.
			c.Fits = c.Source == AssetFromOffering || c.Source == AssetFromOfferingPage || c.Source == AssetFromAI ||
				c.Source == AssetFromStock || c.Source == AssetFromOfficial || c.pinned > 0
		}
		return out
	}
	rankByFit(&out, terms, rules, name)
	return out
}

// sameLink is the form two links are compared in: no fragment, lower-case host.
func sameLink(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	if u.Scheme == "http" {
		u.Scheme = "https"
	}
	// A Next.js image link (/_next/image?url=/images/x.webp&w=640&q=75) is the same picture as its
	// file at any width: compare the file itself, so the picker never shows it twice (2026-12-05:
	// hadia's picker listed each website picture twice).
	if strings.HasSuffix(u.Path, "/_next/image") {
		if inner := u.Query().Get("url"); inner != "" {
			if iu, err := u.Parse(inner); err == nil {
				iu.RawQuery, iu.Fragment = "", ""
				iu.Host = strings.ToLower(iu.Host)
				if iu.Scheme == "http" {
					iu.Scheme = "https"
				}
				return iu.String()
			}
		}
	}
	return u.String()
}

// httpLink returns raw when it is an http(s) address, else "".
func httpLink(raw string) string {
	raw = strings.TrimSpace(raw)
	if httpURL(raw) {
		return raw
	}
	return ""
}

// splitBrandLinks takes the links of the tenant's own brand pictures out of photos (the picker
// sends them as short-lived links) and returns the remaining links and the chosen keys in order.
func splitBrandLinks(photos []string, tenantID uuid.UUID, own map[string]bool) (rest, keys []string) {
	for _, u := range photos {
		if k := brandimages.KeyInLink(u, tenantID); k != "" && own[k] {
			keys = append(keys, k)
			continue
		}
		rest = append(rest, u)
	}
	return rest, keys
}

// Preselected is what the picker would tick for a brief: the best fitting pictures and at most
// one fitting clip, in the picker's order. A video ad made without the picker (WhatsApp, the
// autopilot, an agent's proposal, a series episode) starts from these, so it shows the offering's
// own pictures, the website's real product screens and a matching pool clip (owner, 2026-12-05:
// a POS ad used five generic brand pictures while the picker held the POS screens and an M-Pesa
// demo clip). An error or nothing fitting returns nothing, and the ad keeps its old defaults.
func (f *AssetFinder) Preselected(ctx context.Context, tenantID, briefID uuid.UUID) (photos, clips []string) {
	if f == nil {
		return nil, nil
	}
	c, err := f.Candidates(ctx, tenantID, briefID)
	if err != nil {
		return nil, nil
	}
	return preselectedLinks(c)
}

// preselectedLinks splits the ticked candidates into picture and clip links.
func preselectedLinks(c AssetCandidates) (photos, clips []string) {
	for _, a := range c.Candidates {
		if !a.Preselected || a.URL == "" {
			continue
		}
		if a.Kind == "clip" {
			clips = append(clips, a.URL)
		} else {
			photos = append(photos, a.URL)
		}
	}
	return photos, clips
}
