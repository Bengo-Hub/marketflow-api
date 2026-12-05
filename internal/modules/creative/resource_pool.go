package creative

import (
	"context"
	"embed"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/flp"
	flpseed "github.com/bengobox/marketflow-api/internal/flp/seed"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Brand resource pools (owner, 2026-12-03). A pool is a curated set of real clips and pictures,
// described scene by scene, that ads may use as a scene or copy the style of:
//
//   - the shared Forever pool (flp/seed/resource_pool.json, platform row flp.resource_pool over
//     it): stored once at platform scope and inherited by every FLP tenant, never copied;
//   - a business's own pool (creative/pools/<slug>.json shipped for the platform owner, and the
//     tenant row creative.resource_pool for any tenant): that tenant only.
//
// Only metadata lives in code and settings; the files are optimised copies in object storage,
// stored by the platform owner through POST /admin/resource-pools/{pool}/{id}/file, which keeps
// the key and public address in the pool's files setting. An item with no stored file is never
// offered. Items say what they are good for: "scene" (offered in the picker, prelinked when they
// show the ad's product) and "remix" (a ready style to follow, free of the monthly remix count).

// The platform's shared pool (owner, 2026-12-05): resources that are not about one business,
// such as a real photo of a phone with M-Pesa open, stored once at platform scope (shared_pool.json,
// platform row creative.shared_pool over it) and offered to every tenant. An item with match words
// is used only where a scene or the offering says one of them: a paying scene is drawn from a
// pay_ref picture as a new real scene in the business's own setting (marketflow-ai frames.go).

// Picker sources for pool items.
const (
	AssetFromFLPPool    = "flp_pool"
	AssetFromBrandPool  = "brand_pool"
	AssetFromSharedPool = "shared_pool"
)

// SharedPoolName is the shared pool's name in the admin routes.
const SharedPoolName = "shared"

// Settings keys.
const (
	// FLPResourcePoolKey (platform row) changes the shared Forever pool: {"items":[...]}; an item
	// replaces the shipped one with the same id, "hidden": true takes it out.
	FLPResourcePoolKey = "flp.resource_pool"
	// FLPResourcePoolFilesKey (platform row) is the stored files by item id.
	FLPResourcePoolFilesKey = "flp.resource_pool_files"
	// ResourcePoolKey (tenant row only) is a business's own pool, the same shape.
	ResourcePoolKey = "creative.resource_pool"
	// ResourcePoolFilesKey (tenant row only) is that pool's stored files.
	ResourcePoolFilesKey = "creative.resource_pool_files"
	// SharedPoolKey (platform row) changes the platform's shared pool, the same shape.
	SharedPoolKey = "creative.shared_pool"
	// SharedPoolFilesKey (platform row) is the shared pool's stored files.
	SharedPoolFilesKey = "creative.shared_pool_files"
)

// Media types of pool files: public, so a clip's address never expires inside an ad's metadata,
// and kept apart from the draft types the storage lifecycle deletes by age.
const (
	TypePoolImages = "pool-images"
	TypePoolVideos = "pool-videos"
)

func init() {
	objectstore.Register(objectstore.MediaType{Name: TypePoolImages, Public: true, MaxBytes: 8 << 20,
		Allowed: []string{"image/jpeg", "image/png", "image/webp"}, Image: true})
	objectstore.Register(objectstore.MediaType{Name: TypePoolVideos, Public: true, MaxBytes: 300 << 20,
		Allowed: []string{"video/mp4"}, Scan: objectstore.ScanSkip})
}

// Item uses.
const (
	PoolUseScene = "scene"
	PoolUseRemix = "remix"
	// PoolUseStyle marks a picture kept as a poster look reference only (its layout or light is
	// worth copying, its words are not); it is not offered in the picker.
	PoolUseStyle = "style"
	// PoolUsePayRef marks a shared picture a paying scene is drawn from (a phone with a mobile
	// payment open), sent to marketflow-ai with the ad's photos.
	PoolUsePayRef = "pay_ref"
)

// PoolScene is a moment inside a pool clip.
type PoolScene struct {
	StartS float64  `json:"start_s"`
	EndS   float64  `json:"end_s"`
	Label  string   `json:"label"`
	Tags   []string `json:"tags,omitempty"`
	Says   string   `json:"says,omitempty"`
}

// PoolItem is one resource. Products are FLP catalogue item codes; Offerings are words naming
// the business's offerings it shows (a tenant pool).
type PoolItem struct {
	ID                 string         `json:"id"`
	Kind               string         `json:"kind"` // clip | photo
	File               string         `json:"file"`
	Name               string         `json:"name"`
	Description        string         `json:"description"`
	Products           []string       `json:"products,omitempty"`
	Offerings          []string       `json:"offerings,omitempty"`
	Tags               []string       `json:"tags,omitempty"`
	Seconds            float64        `json:"seconds,omitempty"`
	Width              int            `json:"width,omitempty"`
	Height             int            `json:"height,omitempty"`
	HasVoice           bool           `json:"has_voice,omitempty"`
	MadeBy             string         `json:"made_by,omitempty"`
	Use                []string       `json:"use,omitempty"`
	Caution            string         `json:"caution,omitempty"`
	TranscriptKeywords []string       `json:"transcript_keywords,omitempty"`
	Voice              map[string]any `json:"voice,omitempty"`
	Remix              map[string]any `json:"remix,omitempty"`
	Scenes             []PoolScene    `json:"scenes,omitempty"`
	Hidden             bool           `json:"hidden,omitempty"`
	// Match are the words a scene or the offering must say for a shared item to be used.
	Match []string `json:"match,omitempty"`
}

// matches reports whether text says one of the item's match words (an item without any matches
// everything).
func (it PoolItem) matches(text string) bool {
	if len(it.Match) == 0 {
		return true
	}
	return saysAny(text, it.Match)
}

// saysAny reports whether text has one of the words or phrases as whole words, any case.
func saysAny(text string, words []string) bool {
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" && regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(w)+`\b`).MatchString(text) {
			return true
		}
	}
	return false
}

// PoolFile is a stored, optimised copy of an item.
type PoolFile struct {
	Key         string `json:"key"`
	URL         string `json:"url"`
	Bytes       int64  `json:"bytes,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	StoredAt    string `json:"stored_at,omitempty"`
	// SHA256 is the stored bytes' hash (hex), so a tenant's copy of the same file is recognised and
	// linked instead of stored again (shared_files.go).
	SHA256 string `json:"sha256,omitempty"`
}

// ResourcePool is one pool with its stored files.
type ResourcePool struct {
	// Name is "flp" for the shared Forever pool, else the owning tenant's slug.
	Name   string              `json:"name"`
	Label  string              `json:"label"`
	Source string              `json:"source"`
	Owner  uuid.UUID           `json:"owner"`
	Items  []PoolItem          `json:"items"`
	Files  map[string]PoolFile `json:"files"`
}

// poolFile is the seed file shape.
type poolSeed struct {
	TenantSlug string     `json:"tenant_slug,omitempty"`
	Label      string     `json:"label,omitempty"`
	Items      []PoolItem `json:"items"`
}

//go:embed pools/*.json
var tenantPoolSeeds embed.FS

func parsePoolSeed(raw []byte) poolSeed {
	var s poolSeed
	_ = json.Unmarshal(raw, &s)
	return s
}

// overlayPool lays a settings row over shipped items: same id replaces, hidden removes, new ids
// are added. An unreadable row changes nothing.
func overlayPool(items []PoolItem, row string) []PoolItem {
	if strings.TrimSpace(row) == "" {
		return items
	}
	var over poolSeed
	if json.Unmarshal([]byte(row), &over) != nil {
		return items
	}
	out := slices.Clone(items)
	for _, it := range over.Items {
		if it.ID = strings.TrimSpace(it.ID); it.ID == "" {
			continue
		}
		i := slices.IndexFunc(out, func(x PoolItem) bool { return x.ID == it.ID })
		switch {
		case it.Hidden && i >= 0:
			out = slices.Delete(out, i, i+1)
		case it.Hidden:
		case i >= 0:
			out[i] = it
		default:
			out = append(out, it)
		}
	}
	return out
}

func readPoolFiles(raw string) map[string]PoolFile {
	files := map[string]PoolFile{}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &files)
	}
	return files
}

// FLPPool is the shared Forever pool as configured now.
func FLPPool(ctx context.Context, db *ent.Client) ResourcePool {
	raw, _ := flpseed.SeedFS.ReadFile("resource_pool.json")
	items := parsePoolSeed(raw).Items
	if db != nil {
		items = overlayPool(items, svcconfig.Value(ctx, db, uuid.Nil, FLPResourcePoolKey))
	}
	p := ResourcePool{Name: "flp", Label: "Forever resource", Source: AssetFromFLPPool, Owner: uuid.Nil, Items: items, Files: map[string]PoolFile{}}
	if db != nil {
		p.Files = readPoolFiles(svcconfig.Value(ctx, db, uuid.Nil, FLPResourcePoolFilesKey))
	}
	return p
}

//go:embed shared_pool.json
var sharedPoolSeed []byte

// SharedPool is the platform's shared pool as configured now, for every tenant.
func SharedPool(ctx context.Context, db *ent.Client) ResourcePool {
	seed := parsePoolSeed(sharedPoolSeed)
	items := seed.Items
	if db != nil {
		items = overlayPool(items, svcconfig.Value(ctx, db, uuid.Nil, SharedPoolKey))
	}
	label := seed.Label
	if label == "" {
		label = "Platform resource"
	}
	p := ResourcePool{Name: SharedPoolName, Label: label, Source: AssetFromSharedPool, Owner: uuid.Nil, Items: items, Files: map[string]PoolFile{}}
	if db != nil {
		p.Files = readPoolFiles(svcconfig.Value(ctx, db, uuid.Nil, SharedPoolFilesKey))
	}
	return p
}

// payRefs are the shared pool's stored payment pictures whose match words the text says.
func payRefs(p ResourcePool, text string) []PoolItem {
	var out []PoolItem
	for _, it := range p.Items {
		if f, ok := p.Files[it.ID]; ok && httpURL(f.URL) && !it.isClip() && it.uses(PoolUsePayRef) && len(it.Match) > 0 && it.matches(text) {
			out = append(out, it)
		}
	}
	return out
}

// TenantPool is a business's own pool: its shipped seed (by slug) with its tenant row over it.
func TenantPool(ctx context.Context, db *ent.Client, t *ent.Tenant) (ResourcePool, bool) {
	if t == nil {
		return ResourcePool{}, false
	}
	var seed poolSeed
	if entries, err := tenantPoolSeeds.ReadDir("pools"); err == nil {
		for _, e := range entries {
			raw, err := tenantPoolSeeds.ReadFile("pools/" + e.Name())
			if err != nil {
				continue
			}
			if s := parsePoolSeed(raw); strings.EqualFold(s.TenantSlug, t.Slug) {
				seed = s
				break
			}
		}
	}
	items := seed.Items
	files := map[string]PoolFile{}
	if db != nil {
		items = overlayPool(items, svcconfig.TenantValue(ctx, db, t.ID, ResourcePoolKey))
		files = readPoolFiles(svcconfig.TenantValue(ctx, db, t.ID, ResourcePoolFilesKey))
	}
	if len(items) == 0 {
		return ResourcePool{}, false
	}
	label := seed.Label
	if label == "" {
		label = "Your brand resource"
	}
	return ResourcePool{Name: t.Slug, Label: label, Source: AssetFromBrandPool, Owner: t.ID, Items: items, Files: files}, true
}

// poolsFor are the pools a tenant's ads may use: its own, then the shared Forever pool for an
// FLP business.
func poolsFor(ctx context.Context, db *ent.Client, t *ent.Tenant) []ResourcePool {
	var out []ResourcePool
	if p, ok := TenantPool(ctx, db, t); ok {
		out = append(out, p)
	}
	if t != nil && strings.EqualFold(t.BusinessType, "flp") {
		out = append(out, FLPPool(ctx, db))
	}
	return append(out, SharedPool(ctx, db))
}

func (it PoolItem) uses(u string) bool { return slices.Contains(it.Use, u) }

func (it PoolItem) isClip() bool { return it.Kind == "clip" }

// fitText is what the fit ranking reads: names, words, tags, the products it shows.
func (it PoolItem) fitText() string {
	parts := []string{it.Name, it.Description, strings.Join(it.Tags, " "), strings.Join(it.Offerings, " ")}
	for _, code := range it.Products {
		for _, p := range flp.OfficialProductCatalog {
			if p.ItemCode == code {
				parts = append(parts, p.Name)
			}
		}
	}
	return strings.Join(parts, " ")
}

// showsOffering reports whether the item shows the ad's offering: the same catalogue product,
// or (a business's own pool) one of its offering words in the offering's name.
func (it PoolItem) showsOffering(offering map[string]any) bool {
	if p, ok := catalogueProduct(offering); ok && slices.Contains(it.Products, p.ItemCode) {
		return true
	}
	name := strings.ToLower(str(offering["name"]))
	for _, o := range it.Offerings {
		if o = strings.ToLower(strings.TrimSpace(o)); o != "" && strings.Contains(name, o) {
			return true
		}
	}
	return false
}

// poolPinnedFit is the fit given to a pool item that shows the ad's own product: right after the
// offering's own and official photos, before anything judged on words.
const poolPinnedFit = 900

// poolCandidates are the stored scene items of the tenant's pools, as picker candidates.
func (f *AssetFinder) poolCandidates(ctx context.Context, t *ent.Tenant, offering map[string]any) []AssetCandidate {
	var out []AssetCandidate
	for _, p := range poolsFor(ctx, f.db, t) {
		out = append(out, poolCandidatesOf(p, offering)...)
	}
	return out
}

func poolCandidatesOf(p ResourcePool, offering map[string]any) []AssetCandidate {
	var out []AssetCandidate
	for _, it := range p.Items {
		file, ok := p.Files[it.ID]
		if !ok || !httpURL(file.URL) || !it.uses(PoolUseScene) {
			continue
		}
		// A shared item with match words is offered only for an offering that says one of them
		// (the scene change offers every shared item, scene_change.go).
		if p.Source == AssetFromSharedPool && !it.matches(str(offering["name"])+" "+str(offering["description"])) {
			continue
		}
		c := AssetCandidate{URL: file.URL, Source: p.Source, From: it.Name, text: it.fitText()}
		if it.isClip() {
			c.Kind, c.DurationS = "clip", it.Seconds
		}
		if it.showsOffering(offering) {
			c.pinned = poolPinnedFit
		}
		out = append(out, c)
	}
	return out
}

// PoolRemix is a ready style from a pool, offered on a video ad.
type PoolRemix struct {
	ID    string         `json:"id"`
	Pool  string         `json:"pool"`
	Name  string         `json:"name"`
	Label string         `json:"label"`
	Remix map[string]any `json:"remix"`
	// Fits is true when the item shows the ad's own product; the best fitting one is Preselected.
	Fits        bool   `json:"fits"`
	Preselected bool   `json:"preselected"`
	Caution     string `json:"caution,omitempty"`
}

// maxPoolRemixes caps the styles offered on one ad.
const maxPoolRemixes = 4

// poolRemixes are the remix styles the tenant's pools offer for an ad, fitting ones first; the
// first fitting one is preselected.
func poolRemixes(pools []ResourcePool, offering map[string]any) []PoolRemix {
	var fit, rest []PoolRemix
	for _, p := range pools {
		for _, it := range p.Items {
			r := cleanRemix(it.Remix)
			if r == nil || !it.uses(PoolUseRemix) {
				continue
			}
			pr := PoolRemix{ID: it.ID, Pool: p.Name, Name: it.Name, Label: p.Label, Remix: r, Caution: it.Caution}
			if it.showsOffering(offering) {
				pr.Fits = true
				fit = append(fit, pr)
			} else {
				rest = append(rest, pr)
			}
		}
	}
	out := append(fit, rest...)
	if len(out) > maxPoolRemixes {
		out = out[:maxPoolRemixes]
	}
	if len(out) > 0 && out[0].Fits {
		out[0].Preselected = true
	}
	return out
}

// poolRemixByID finds a pool style by item id among the tenant's pools.
func poolRemixByID(ctx context.Context, db *ent.Client, t *ent.Tenant, id string) (map[string]any, bool) {
	id = strings.TrimSpace(id)
	for _, p := range poolsFor(ctx, db, t) {
		for _, it := range p.Items {
			if it.ID == id && it.uses(PoolUseRemix) {
				if r := cleanRemix(it.Remix); r != nil {
					return r, true
				}
			}
		}
	}
	return nil, false
}

// poolFootage describes a clip link that is a stored pool clip (footage_info.go).
func poolFootage(db *ent.Client) FootageDescriber {
	return func(ctx context.Context, tenantID uuid.UUID, url string) (FootageInfo, bool) {
		t, err := db.Tenant.Get(ctx, tenantID)
		if err != nil {
			return FootageInfo{}, false
		}
		for _, p := range poolsFor(ctx, db, t) {
			if fi, ok := p.footageFor(url); ok {
				return fi, true
			}
		}
		return FootageInfo{}, false
	}
}

func (p ResourcePool) footageFor(url string) (FootageInfo, bool) {
	for _, it := range p.Items {
		file, ok := p.Files[it.ID]
		if !ok || !it.isClip() || sameLink(file.URL) != sameLink(url) {
			continue
		}
		desc := it.Description
		if it.Caution != "" {
			desc += " Caution: " + it.Caution
		}
		fi := FootageInfo{Name: it.Name, Description: desc, Seconds: it.Seconds, HasVoice: it.HasVoice}
		for _, s := range it.Scenes {
			fi.Scenes = append(fi.Scenes, FootageScene(s))
		}
		return fi, true
	}
	return FootageInfo{}, false
}

// poolKey is where an item's file is stored: under the pool's owner (the platform for the shared
// pool), named by the item and a short content hash so a new file gets a new address.
func poolKey(store *objectstore.Store, owner uuid.UUID, kind, id, hash, ext string) (string, error) {
	mt := TypePoolImages
	if kind == "clip" {
		mt = TypePoolVideos
	}
	if len(hash) > 10 {
		hash = hash[:10]
	}
	return store.Key(objectstore.Owner{TenantID: owner.String()}, mt, id+"-"+hash+ext)
}

// storedNow is the time a file was stored, as kept.
func storedNow(now time.Time) string { return now.UTC().Format(time.RFC3339) }

// sharedCandidates are the shared pool's stored scene items as picker tiles, whatever the
// offering: the owner picks one when changing a scene (scene_change.go).
func sharedCandidates(p ResourcePool) []AssetCandidate {
	var out []AssetCandidate
	for _, it := range p.Items {
		file, ok := p.Files[it.ID]
		if !ok || !httpURL(file.URL) || !it.uses(PoolUseScene) {
			continue
		}
		c := AssetCandidate{URL: file.URL, Source: p.Source, From: it.Name, text: it.fitText()}
		if it.isClip() {
			c.Kind, c.DurationS = "clip", it.Seconds
		}
		out = append(out, c)
	}
	return out
}
