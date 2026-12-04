package creative

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Shared files a Forever business's Brand images link to instead of copying (owner, 2026-12-04;
// brandimages/shared.go): the shared resource pool's stored files, the official Forever photos
// (kept at platform scope, read from verified Forever sites) and the featured product pictures every
// Forever /p page shows (marketflow-ui public/images/public-profile/featured-products).

// featuredPath is where the portal serves the shared featured product pictures.
const featuredPath = "/images/public-profile/featured-products/"

// SharedFiles recognises a shared file by its address, or by the SHA-256 of its bytes for pool
// files. portalURL is the portal the featured pictures are served from.
func SharedFiles(db *ent.Client, portalURL string) brandimages.SharedLookup {
	portal, _ := url.Parse(strings.TrimRight(strings.TrimSpace(portalURL), "/"))
	return func(ctx context.Context, link, sum string) (brandimages.SharedFile, bool) {
		if sf, ok := featuredFile(portal, link); ok {
			return sf, true
		}
		pool := FLPPool(ctx, db)
		for _, it := range pool.Items {
			f, ok := pool.Files[it.ID]
			if !ok || it.isClip() || !httpURL(f.URL) {
				continue
			}
			if (link != "" && sameLink(f.URL) == sameLink(link)) || (sum != "" && strings.EqualFold(f.SHA256, sum)) {
				return brandimages.SharedFile{URL: f.URL, Source: brandimages.SharedPool, Name: it.Name, ContentType: f.ContentType,
					Width: it.Width, Height: it.Height}, true
			}
		}
		if link == "" || db == nil {
			return brandimages.SharedFile{}, false
		}
		var photos map[string]officialPhoto
		if raw := svcconfig.Value(ctx, db, uuid.Nil, FLPOfficialPhotosKey); raw != "" && json.Unmarshal([]byte(raw), &photos) == nil {
			for _, p := range photos {
				if strings.HasPrefix(p.URL, "https://") && sameLink(p.URL) == sameLink(link) {
					return brandimages.SharedFile{URL: p.URL, Source: brandimages.SharedOfficial, Name: p.Alt}, true
				}
			}
		}
		return brandimages.SharedFile{}, false
	}
}

// featuredFile is a featured product picture on the portal, served directly or through the
// portal's image proxy (/_next/image?url=...); it is linked at the portal's own https address.
func featuredFile(portal *url.URL, link string) (brandimages.SharedFile, bool) {
	if portal == nil || portal.Scheme != "https" || portal.Host == "" || link == "" {
		return brandimages.SharedFile{}, false
	}
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || !strings.EqualFold(u.Hostname(), portal.Hostname()) {
		return brandimages.SharedFile{}, false
	}
	p := u.Path
	if inner := u.Query().Get("url"); inner != "" {
		if iu, err := url.Parse(inner); err == nil && (iu.Host == "" || strings.EqualFold(iu.Hostname(), portal.Hostname())) {
			p = iu.Path
		}
	}
	if !strings.HasPrefix(p, featuredPath) || strings.Contains(p, "..") || len(p) == len(featuredPath) {
		return brandimages.SharedFile{}, false
	}
	name := strings.TrimSuffix(p[len(featuredPath):], "/")
	return brandimages.SharedFile{URL: "https://" + portal.Host + p, Source: brandimages.SharedFeatured, Name: name}, true
}
