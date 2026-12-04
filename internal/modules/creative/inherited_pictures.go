package creative

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Inherited pictures (owner, 2026-12-04): a Forever business's Brand images show the shared
// pictures every Forever business may use (its featured product pictures, the shared pool's stored
// pictures and the official Forever photos) as links, written nowhere and copied nowhere; a
// business with its own pool (Codevertex) sees its pool the same way. They count toward the setup
// checklist's brand pictures step, so it ticks itself for a Forever business.

// InheritedPictures lists the shared files a business inherits. Clips are listed too (they count
// for the checklist); Brand images shows only the pictures.
func InheritedPictures(db *ent.Client, portalURL string) brandimages.InheritedLookup {
	portal, _ := url.Parse(strings.TrimRight(strings.TrimSpace(portalURL), "/"))
	return func(ctx context.Context, t *ent.Tenant) []brandimages.SharedFile {
		if t == nil {
			return nil
		}
		var out []brandimages.SharedFile
		seen := map[string]bool{}
		add := func(sf brandimages.SharedFile) {
			if brandimages.IsSharedKey(sf.URL) && !seen[sf.URL] {
				seen[sf.URL] = true
				out = append(out, sf)
			}
		}
		addPool := func(p ResourcePool) {
			for _, it := range p.Items {
				f, ok := p.Files[it.ID]
				if !ok || !it.uses(PoolUseScene) {
					continue
				}
				ct := f.ContentType
				if ct == "" && it.isClip() {
					ct = "video/mp4"
				}
				add(brandimages.SharedFile{URL: f.URL, Source: brandimages.SharedPool, Name: it.Name, ContentType: ct,
					Width: it.Width, Height: it.Height})
			}
		}
		if p, ok := TenantPool(ctx, db, t); ok {
			addPool(p)
		}
		if !strings.EqualFold(t.BusinessType, "flp") {
			return out
		}
		// The featured products the business's /p page shows (its own list or the shared one).
		if list, ok := shareddefaults.Meta(t)["offerings"].([]any); ok && portal != nil {
			for _, o := range list {
				m, _ := o.(map[string]any)
				p := strings.TrimSpace(str(m["image_url"]))
				if strings.HasPrefix(p, "/") {
					p = portal.Scheme + "://" + portal.Host + p
				}
				if sf, ok := featuredFile(portal, p); ok {
					sf.Name, sf.ContentType = str(m["name"]), "image/jpeg"
					add(sf)
				}
			}
		}
		addPool(FLPPool(ctx, db))
		if db != nil {
			var photos map[string]officialPhoto
			if raw := svcconfig.Value(ctx, db, uuid.Nil, FLPOfficialPhotosKey); raw != "" && json.Unmarshal([]byte(raw), &photos) == nil {
				for _, p := range photos {
					add(brandimages.SharedFile{URL: p.URL, Source: brandimages.SharedOfficial, Name: p.Alt, ContentType: "image/jpeg"})
				}
			}
		}
		return out
	}
}
