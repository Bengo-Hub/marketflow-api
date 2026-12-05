package creative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/platform/reqid"
)

// Free stock photos for the picture picker (owner, 2026-12-03, plan item 35 phase 2). When the ad
// needs a scene the business has no photo of (a street, a shop, people in a classroom), licensed
// free stock photos are searched before any picture is made with AI, which costs credits: Pexels
// first, Unsplash when Pexels has nothing that fits. Both licences allow free commercial use with
// no permission; Unsplash asks that its photos are shown from its own links (hotlinked, never
// copied), that the photographer and Unsplash are credited with referral links, and that its
// download endpoint is called when a photo is used. So in the picker stock photos are shown from
// the provider's own links with their credit in the brief's metadata, and the credit shows on the
// tile. Once a ticked stock photo is used by an ad, a copy is kept in Brand images with its credit
// (asset_keep.go), as both licences allow for a photo that is used, so the ad does not depend on
// the provider's link.

// Stock photo providers.
const (
	StockPexels   = "pexels"
	StockUnsplash = "unsplash"
)

// StockPhoto is one stock photo with what its licence asks to keep.
type StockPhoto struct {
	ID       string `json:"id"` // provider:photo id
	URL      string `json:"url"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Alt      string `json:"alt,omitempty"`
	Provider string `json:"provider"`
	// PageURL is the photo's page on the provider; Photographer and PhotographerURL the credit.
	PageURL         string `json:"page_url,omitempty"`
	Photographer    string `json:"photographer,omitempty"`
	PhotographerURL string `json:"photographer_url,omitempty"`
	Licence         string `json:"licence"`
	LicenceURL      string `json:"licence_url"`
	// downloadLocation is Unsplash's endpoint to call when the photo is used; never sent out.
	DownloadLocation string `json:"download_location,omitempty"`
	Query            string `json:"query,omitempty"`
	AddedAt          string `json:"added_at,omitempty"`
}

// stockLicence is each provider's licence name and page.
var stockLicence = map[string][2]string{
	StockPexels:   {"Pexels License", "https://www.pexels.com/license/"},
	StockUnsplash: {"Unsplash License", "https://unsplash.com/license"},
}

// StockSearcher searches the configured providers, cached, within their rate limits.
type StockSearcher struct {
	pexelsKey, unsplashKey, app string
	// saved reads a provider's key saved in the platform's Providers page (stock_keys.go); it wins over
	// the env key. nil uses the env keys only.
	saved  func(provider string) string
	hc     *http.Client
	cache  *sharedcache.Aside
	logger *zap.Logger
	// base addresses, overridden by tests.
	pexelsBase, unsplashBase string
	cacheFor                 time.Duration
	mu                       sync.Mutex
	coolUntil                map[string]time.Time
	nowFn                    func() time.Time
}

// NewStockSearcher builds the searcher; nil when no provider key is set.
func NewStockSearcher(pexelsKey, unsplashKey, app string, cache *sharedcache.Aside, logger *zap.Logger) *StockSearcher {
	pexelsKey, unsplashKey = strings.TrimSpace(pexelsKey), strings.TrimSpace(unsplashKey)
	// Built even with no env key: keys saved in the platform's Providers page turn it on (WithSavedKeys).
	if strings.TrimSpace(app) == "" {
		app = "marketflow"
	}
	return &StockSearcher{pexelsKey: pexelsKey, unsplashKey: unsplashKey, app: app, hc: reqid.Client(10 * time.Second),
		cache: cache, logger: logger.Named("creative.stock"), pexelsBase: "https://api.pexels.com", unsplashBase: "https://api.unsplash.com",
		cacheFor: 24 * time.Hour, coolUntil: map[string]time.Time{}, nowFn: time.Now}
}

// Providers lists the configured providers in the order they are asked.
func (s *StockSearcher) Providers() []string {
	if s == nil {
		return nil
	}
	var out []string
	if s.key(StockPexels) != "" {
		out = append(out, StockPexels)
	}
	if s.key(StockUnsplash) != "" {
		out = append(out, StockUnsplash)
	}
	return out
}

// errRateLimited is a provider asking us to wait; it is skipped until then.
var errRateLimited = errors.New("stock provider rate limit reached")

// Search asks one provider for photos of query, cached per provider and query.
func (s *StockSearcher) Search(ctx context.Context, provider, query string, n int) ([]StockPhoto, error) {
	query = strings.Join(strings.Fields(strings.ToLower(query)), " ")
	if query == "" || n <= 0 {
		return nil, nil
	}
	key := sharedcache.Key("marketflow", "stock", provider, url.QueryEscape(query), strconv.Itoa(n))
	return sharedcache.GetOrSetTTL(ctx, s.cache, key, func(ctx context.Context) ([]StockPhoto, time.Duration, error) {
		list, err := s.search(ctx, provider, query, n)
		if err != nil {
			return nil, 0, err
		}
		return list, s.cacheFor, nil
	})
}

func (s *StockSearcher) cooling(provider string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nowFn().Before(s.coolUntil[provider])
}

func (s *StockSearcher) coolFor(provider string, d time.Duration) {
	if d <= 0 || d > 2*time.Hour {
		d = 15 * time.Minute
	}
	s.mu.Lock()
	s.coolUntil[provider] = s.nowFn().Add(d)
	s.mu.Unlock()
	s.logger.Info("stock provider resting after its rate limit", zap.String("provider", provider), zap.Duration("for", d))
}

// search runs one provider's request: one more try after a short jittered pause on a network or
// server error; a rate limit rests the provider instead of retrying.
func (s *StockSearcher) search(ctx context.Context, provider, query string, n int) ([]StockPhoto, error) {
	if s.cooling(provider) {
		return nil, errRateLimited
	}
	var req *http.Request
	var err error
	switch provider {
	case StockPexels:
		if s.key(StockPexels) == "" {
			return nil, nil
		}
		q := url.Values{"query": {query}, "per_page": {strconv.Itoa(min(n, 30))}}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, s.pexelsBase+"/v1/search?"+q.Encode(), nil)
		if err == nil {
			req.Header.Set("Authorization", s.key(StockPexels))
		}
	case StockUnsplash:
		if s.key(StockUnsplash) == "" {
			return nil, nil
		}
		q := url.Values{"query": {query}, "per_page": {strconv.Itoa(min(n, 30))}, "content_filter": {"high"}}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, s.unsplashBase+"/search/photos?"+q.Encode(), nil)
		if err == nil {
			req.Header.Set("Authorization", "Client-ID "+s.key(StockUnsplash))
			req.Header.Set("Accept-Version", "v1")
		}
	default:
		return nil, fmt.Errorf("unknown stock provider %q", provider)
	}
	if err != nil {
		return nil, err
	}
	var body []byte
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			pause := 300*time.Millisecond + time.Duration(rand.IntN(400))*time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(pause):
			}
		}
		resp, derr := s.hc.Do(req.Clone(ctx))
		if derr != nil {
			err = derr
			continue
		}
		body, _ = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-Ratelimit-Remaining") == "0"):
			s.coolFor(provider, retryAfter(resp.Header, s.nowFn()))
			return nil, errRateLimited
		case resp.StatusCode >= 500:
			err = fmt.Errorf("%s %d", provider, resp.StatusCode)
			continue
		case resp.StatusCode != http.StatusOK:
			return nil, fmt.Errorf("%s %d", provider, resp.StatusCode)
		}
		if resp.Header.Get("X-Ratelimit-Remaining") == "0" {
			s.coolFor(provider, retryAfter(resp.Header, s.nowFn()))
		}
		err = nil
		break
	}
	if err != nil {
		return nil, err
	}
	if provider == StockPexels {
		return parsePexels(body, query)
	}
	return parseUnsplash(body, query, s.app)
}

// retryAfter reads how long a provider asks us to wait: Retry-After seconds, else the reset time
// (Pexels sends a Unix time), else 0 (the default rest).
func retryAfter(h http.Header, now time.Time) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	if ts, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-Ratelimit-Reset")), 10, 64); err == nil && ts > now.Unix() {
		return time.Unix(ts, 0).Sub(now)
	}
	return 0
}

func parsePexels(body []byte, query string) ([]StockPhoto, error) {
	var out struct {
		Photos []struct {
			ID              int64  `json:"id"`
			Width           int    `json:"width"`
			Height          int    `json:"height"`
			URL             string `json:"url"`
			Alt             string `json:"alt"`
			Photographer    string `json:"photographer"`
			PhotographerURL string `json:"photographer_url"`
			Src             struct {
				Large2x string `json:"large2x"`
				Large   string `json:"large"`
			} `json:"src"`
		} `json:"photos"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("pexels: unreadable answer: %w", err)
	}
	lic := stockLicence[StockPexels]
	list := make([]StockPhoto, 0, len(out.Photos))
	for _, p := range out.Photos {
		link := firstNonEmpty(p.Src.Large2x, p.Src.Large)
		if !httpURL(link) {
			continue
		}
		list = append(list, StockPhoto{ID: StockPexels + ":" + strconv.FormatInt(p.ID, 10), URL: link, Width: p.Width, Height: p.Height,
			Alt: p.Alt, Provider: StockPexels, PageURL: p.URL, Photographer: p.Photographer, PhotographerURL: p.PhotographerURL,
			Licence: lic[0], LicenceURL: lic[1], Query: query})
	}
	return list, nil
}

func parseUnsplash(body []byte, query, app string) ([]StockPhoto, error) {
	var out struct {
		Results []struct {
			ID             string `json:"id"`
			Width          int    `json:"width"`
			Height         int    `json:"height"`
			AltDescription string `json:"alt_description"`
			Description    string `json:"description"`
			URLs           struct {
				Regular string `json:"regular"`
			} `json:"urls"`
			Links struct {
				HTML             string `json:"html"`
				DownloadLocation string `json:"download_location"`
			} `json:"links"`
			User struct {
				Name  string `json:"name"`
				Links struct {
					HTML string `json:"html"`
				} `json:"links"`
			} `json:"user"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("unsplash: unreadable answer: %w", err)
	}
	lic := stockLicence[StockUnsplash]
	list := make([]StockPhoto, 0, len(out.Results))
	for _, p := range out.Results {
		if !httpURL(p.URLs.Regular) {
			continue
		}
		list = append(list, StockPhoto{ID: StockUnsplash + ":" + p.ID, URL: p.URLs.Regular, Width: p.Width, Height: p.Height,
			Alt: firstNonEmpty(p.AltDescription, p.Description), Provider: StockUnsplash,
			PageURL: referral(p.Links.HTML, app), Photographer: p.User.Name, PhotographerURL: referral(p.User.Links.HTML, app),
			Licence: lic[0], LicenceURL: lic[1], DownloadLocation: p.Links.DownloadLocation, Query: query})
	}
	return list, nil
}

// referral adds Unsplash's required referral parameters to a link to its site.
func referral(link, app string) string {
	u, err := url.Parse(link)
	if err != nil || link == "" {
		return link
	}
	q := u.Query()
	q.Set("utm_source", app)
	q.Set("utm_medium", "referral")
	u.RawQuery = q.Encode()
	return u.String()
}

// MarkUsed tells Unsplash a photo was used (its API guidelines: call the photo's download
// location when it is chosen). Pexels asks for nothing. A failure is logged, never retried.
func (s *StockSearcher) MarkUsed(ctx context.Context, p StockPhoto) {
	if p.Provider != StockUnsplash || p.DownloadLocation == "" || s.key(StockUnsplash) == "" {
		return
	}
	u, err := url.Parse(p.DownloadLocation)
	if err != nil {
		return
	}
	host := strings.ToLower(u.Hostname())
	api, _ := url.Parse(s.unsplashBase)
	if !(host == "unsplash.com" || strings.HasSuffix(host, ".unsplash.com") || (api != nil && host == strings.ToLower(api.Hostname()))) {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.DownloadLocation, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Client-ID "+s.key(StockUnsplash))
	resp, err := s.hc.Do(req)
	if err != nil {
		s.logger.Info("unsplash download not recorded", zap.String("photo", p.ID), zap.Error(err))
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// stockQueries are the searches for an offering, most specific first: its words with the country,
// then its words alone. Stock libraries know scenes, not products, so the words are kept short.
func stockQueries(pb pictureBrief) []string {
	words := offeringWords(firstNonEmpty(pb.Name, pictureExcerpt(pb.Description, 60)), 4)
	if len(words) == 0 {
		return nil
	}
	base := strings.Join(words, " ")
	var out []string
	if c := strings.ToLower(strings.TrimSpace(pb.Country)); c != "" {
		out = append(out, base+" "+c)
		if a := offeringWords(pb.Audience, 2); len(a) > 0 {
			out = append(out, strings.Join(a, " ")+" "+c)
		}
	}
	return append(out, base)
}

// offeringWords are up to n plain words of s worth searching for, in order.
func offeringWords(s string, n int) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(w) < 3 || fitStopWords[w] || stockNoise[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if len(out) == n {
			break
		}
	}
	return out
}

// stockNoise are words of offering names that only confuse a stock search.
var stockNoise = map[string]bool{"forever": true, "pack": true, "kit": true, "offer": true, "promo": true, "sale": true, "new": true, "the": true, "for": true}

// stockFits reports whether a stock photo fits the offering: its description shares a word (or a
// synonym) with the offering, or it has no description to judge by.
func stockFits(p StockPhoto, terms []string) bool {
	if strings.TrimSpace(p.Alt) == "" || len(terms) == 0 {
		return true
	}
	return fitScore(terms, p.Alt) > 0
}

// findStock looks for up to need fitting photos: Pexels first, then Unsplash for what is still
// missing, each query in turn; photos already kept for the brief are skipped.
func (s *StockSearcher) findStock(ctx context.Context, pb pictureBrief, need int, have map[string]bool) []StockPhoto {
	if s == nil || need <= 0 {
		return nil
	}
	terms := offeringTerms(pb.Name + " " + pb.Description)
	var out []StockPhoto
	for _, provider := range s.Providers() {
		for _, q := range stockQueries(pb) {
			if len(out) >= need {
				return out
			}
			list, err := s.Search(ctx, provider, q, 15)
			if err != nil {
				s.logger.Info("stock search failed", zap.String("provider", provider), zap.Error(err))
				break // this provider is resting or failing: ask the next one
			}
			for _, p := range list {
				if len(out) >= need {
					break
				}
				if have[p.ID] || !stockFits(p, terms) {
					continue
				}
				have[p.ID] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// AssetFromStock is a free stock photo kept for the brief.
const AssetFromStock = "stock"

// stockLabel is the plain words a stock photo's tile carries.
const stockLabel = "Stock photo"

// metaStockPictures is the brief metadata key holding the stock photos found for it.
const metaStockPictures = "stock_pictures"

// StockCredit is what a stock photo's tile shows: who took it, where, and under which licence.
type StockCredit struct {
	Photographer    string `json:"photographer,omitempty"`
	PhotographerURL string `json:"photographer_url,omitempty"`
	Provider        string `json:"provider"`
	PageURL         string `json:"page_url,omitempty"`
	Licence         string `json:"licence"`
	LicenceURL      string `json:"licence_url"`
}

// readStock is the stock photos kept for a brief, oldest first.
func readStock(meta map[string]any) []StockPhoto {
	raw, ok := meta[metaStockPictures]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []StockPhoto
	_ = json.Unmarshal(b, &out)
	return out
}

// WithSavedKeys reads the providers' keys saved in the platform's Providers page; a saved key
// wins over the env key.
func (s *StockSearcher) WithSavedKeys(saved func(provider string) string) *StockSearcher {
	if s != nil {
		s.saved = saved
	}
	return s
}

// key is a provider's key: the saved one, else the env one; "" when neither is set.
func (s *StockSearcher) key(provider string) string {
	if s == nil {
		return ""
	}
	if s.saved != nil {
		if k := strings.TrimSpace(s.saved(provider)); k != "" {
			return k
		}
	}
	switch provider {
	case StockPexels:
		return s.pexelsKey
	case StockUnsplash:
		return s.unsplashKey
	}
	return ""
}
