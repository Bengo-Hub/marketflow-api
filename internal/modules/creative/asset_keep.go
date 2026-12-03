package creative

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Ticked pictures whose links do not last (owner, 2026-12-03). A Facebook or Instagram picture is
// a signed CDN link that expires after some days, and a stock photo is a provider link. When one is
// used by a poster or a video ad (a storyboard and its render read the video ad's pictures), a copy
// is kept in the tenant's Brand images first (brandimages.KeepLinked: the same storage, checks and
// limits as an upload, a stock photo's credit kept with it, one copy per provider id) and the ad
// carries the stored copy's key, signed only when a job is sent. A copy that fails (storage off,
// the library full, the link already gone) leaves the link in the ad, logged.

// LinkedPictureStore keeps a copy of a linked picture (brandimages.Service.KeepLinked).
type LinkedPictureStore interface {
	KeepLinked(ctx context.Context, tenantID uuid.UUID, link string, o brandimages.LinkedOrigin) (string, error)
}

// WithLinkedPictures keeps copies of ticked social and stock pictures when an ad uses them.
func (s *Service) WithLinkedPictures(k LinkedPictureStore) *Service {
	s.keeper = k
	return s
}

// keepRules are the keeping settings from creative.asset_candidates: keep_linked (default true)
// turns copying off for a tenant or the platform, keep_seconds bounds the copies of one request.
type keepRules struct {
	On  bool
	For time.Duration
}

func keepRulesFrom(obj map[string]any) keepRules {
	r := keepRules{On: true, For: 20 * time.Second}
	if v, ok := obj["keep_linked"].(bool); ok {
		r.On = v
	}
	r.For = time.Duration(intIn(obj["keep_seconds"], 3, 60, int(r.For/time.Second))) * time.Second
	return r
}

// Hosts of Facebook's and Instagram's signed picture links.
var socialHosts = []string{"fbcdn.net", "cdninstagram.com"}

// linkedOrigin says whether a ticked link is a social or stock picture to keep, and what is known
// of it. A stock photo is kept only when the brief lists it (its credit is known); any Facebook or
// Instagram CDN link is kept, since all of them expire.
func linkedOrigin(link string, stock []StockPhoto) (brandimages.LinkedOrigin, bool) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Host == "" {
		return brandimages.LinkedOrigin{}, false
	}
	key := sameLink(link)
	for _, p := range stock {
		if p.ID != "" && sameLink(p.URL) == key {
			return brandimages.LinkedOrigin{From: brandimages.LinkedStock, SourceID: p.ID, Caption: strings.TrimSpace(p.Alt),
				Credit: &brandimages.Credit{Photographer: p.Photographer, PhotographerURL: p.PhotographerURL, Provider: p.Provider,
					PageURL: p.PageURL, Licence: p.Licence, LicenceURL: p.LicenceURL}}, true
		}
	}
	if id := socialSourceID(link); id != "" {
		return brandimages.LinkedOrigin{From: brandimages.LinkedSocial, SourceID: id}, true
	}
	return brandimages.LinkedOrigin{}, false
}

// socialSourceID is a Facebook or Instagram CDN picture's lasting id: the platform and the link's
// path (the file name stays; the signature in the query changes and expires). "" for other links.
func socialSourceID(link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range socialHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			platform := "facebook"
			if h == "cdninstagram.com" {
				platform = "instagram"
			}
			if u.Path == "" || u.Path == "/" {
				return ""
			}
			return platform + ":" + u.Path
		}
	}
	return ""
}

// keepLinkedPictures keeps copies of the ticked social and stock pictures in photos. It returns the
// links left (the rest, and any whose copy failed) and the stored copies' keys, in the order ticked.
func (s *Service) keepLinkedPictures(ctx context.Context, tenantID uuid.UUID, brief *ent.CreativeBrief, photos []string) (rest, keys []string) {
	if s.keeper == nil || len(photos) == 0 {
		return photos, nil
	}
	rules := keepRulesFrom(nil)
	if s.db != nil {
		rules = keepRulesFrom(svcconfig.Object(ctx, s.db, tenantID, AssetCandidatesKey))
	}
	if !rules.On {
		return photos, nil
	}
	var stock []StockPhoto
	if brief != nil {
		stock = readStock(brief.Metadata)
	}
	type job struct {
		at     int
		origin brandimages.LinkedOrigin
	}
	var jobs []job
	for i, u := range photos {
		if o, ok := linkedOrigin(u, stock); ok {
			jobs = append(jobs, job{i, o})
		}
	}
	if len(jobs) == 0 {
		return photos, nil
	}
	ctx, cancel := context.WithTimeout(ctx, rules.For)
	defer cancel()
	kept := make([]string, len(photos))
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			key, err := s.keeper.KeepLinked(ctx, tenantID, photos[j.at], j.origin)
			if err != nil {
				s.logger.Warn("linked picture not kept, the ad uses its link", zap.String("tenant", tenantID.String()),
					zap.String("from", j.origin.From), zap.String("source_id", j.origin.SourceID), zap.Error(err))
				return
			}
			kept[j.at] = key
		}(j)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i, u := range photos {
		switch k := kept[i]; {
		case k == "":
			rest = append(rest, u)
		case !seen[k]: // the same picture ticked twice is used once
			seen[k] = true
			keys = append(keys, k)
		}
	}
	return rest, keys
}

// appendNew adds the keys of add not already in list, in order.
func appendNew(list, add []string) []string {
	out := append([]string{}, list...)
	for _, k := range add {
		if !contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// linkedLabel is the tile label of a kept copy, the same as its source's tile; "" for other pictures.
func linkedLabel(img brandimages.Image) string {
	switch {
	case img.LinkedFrom == brandimages.LinkedStock:
		return stockLabel
	case img.LinkedFrom == brandimages.LinkedSocial && strings.HasPrefix(img.LinkedID, "instagram:"):
		return socialInstagramLabel
	case img.LinkedFrom == brandimages.LinkedSocial:
		return socialFacebookLabel
	}
	return ""
}
