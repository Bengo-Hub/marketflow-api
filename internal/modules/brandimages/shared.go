package brandimages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/publicweb"
)

// Link, don't copy (owner, 2026-12-04): many Forever businesses show the same pictures (the shared
// featured product pictures on their /p page, the official Forever photos, the shared resource
// pool, stock photos). Storing a copy for every business costs space for the same bytes. A picture
// that is one of these shared files becomes a link to the one shared file instead: the Brand
// images entry keeps the shared file's public address as its key and says where it came from
// (Image.Shared). A link stores nothing for the tenant, does not count toward the plan's kept files
// or space, and is never deleted with the tenant's files. A picture that is not shared is stored as
// before.

// Where a linked shared file comes from (Image.Shared).
const (
	SharedPool     = "pool"
	SharedOfficial = "official"
	SharedFeatured = "featured"
	SharedStock    = "stock"
)

// SharedFile is a file kept once for many tenants.
type SharedFile struct {
	// URL is its permanent public address, the linked entry's key.
	URL         string
	Source      string // SharedPool, SharedOfficial, SharedFeatured or SharedStock
	Name        string
	ContentType string
	Width       int
	Height      int
}

// SharedLookup finds the shared file a picture is, by its web address or by the SHA-256 (hex) of
// its bytes; either may be empty.
type SharedLookup func(ctx context.Context, link, sum string) (SharedFile, bool)

// InheritedLookup lists the shared files a business inherits without any entry of its own (a
// Forever business: its featured product pictures, the shared pool, the official photos).
type InheritedLookup func(ctx context.Context, t *ent.Tenant) []SharedFile

// WithInherited sets the inherited files Brand images shows and the checklist counts.
func (s *Service) WithInherited(l InheritedLookup) *Service {
	s.inherited = l
	return s
}

// Inherited are the shared files the tenant inherits (pictures and clips).
func (s *Service) Inherited(ctx context.Context, t *ent.Tenant) []SharedFile {
	if s == nil || s.inherited == nil || t == nil {
		return nil
	}
	return s.inherited(ctx, t)
}

// inheritedViews are the inherited pictures not already listed as the tenant's own entries, as
// read-only views (no delete: they are not the tenant's).
func (s *Service) inheritedViews(ctx context.Context, t *ent.Tenant) []View {
	listed := map[string]bool{}
	for _, img := range Read(t.Metadata) {
		listed[img.Key] = true
	}
	var out []View
	for _, sf := range s.Inherited(ctx, t) {
		if listed[sf.URL] || (sf.ContentType != "" && !strings.HasPrefix(sf.ContentType, "image/")) {
			continue
		}
		out = append(out, View{ID: SharedID(sf.URL), URL: sf.URL, ContentType: firstType(sf.ContentType),
			Width: sf.Width, Height: sf.Height, Name: sf.Name, Shared: sf.Source, Inherited: true})
	}
	return out
}

// SharedID names an inherited picture: always the same for the same address.
func SharedID(link string) string {
	sum := sha256.Sum256([]byte(link))
	return "shared-" + hex.EncodeToString(sum[:8])
}

func firstType(ct string) string {
	if ct == "" {
		return "image/jpeg"
	}
	return ct
}

// WithShared sets how shared files are recognised; nil (the default) recognises none.
func (s *Service) WithShared(l SharedLookup) *Service {
	s.shared = l
	return s
}

// IsSharedKey reports whether a Brand images key is a link to a shared file (a public https
// address) rather than one of the tenant's own stored objects.
func IsSharedKey(key string) bool {
	return strings.HasPrefix(key, "https://") && !strings.Contains(key, "..")
}

// Usable reports whether a tenant's ads may use the key: its own stored object or a shared link.
// Deleting checks Owned only, so a shared file is never deleted for one tenant.
func Usable(key string, tenantID uuid.UUID) bool {
	return Owned(key, tenantID) || IsSharedKey(key)
}

// sha256Hex is the hex SHA-256 of b ("" for none).
func sha256Hex(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sharedFor is the shared file a picture is, by its address or its bytes.
func (s *Service) sharedFor(ctx context.Context, link string, raw []byte) (SharedFile, bool) {
	if s.shared == nil {
		return SharedFile{}, false
	}
	sf, ok := s.shared(ctx, strings.TrimSpace(link), sha256Hex(raw))
	if !ok || !IsSharedKey(sf.URL) {
		return SharedFile{}, false
	}
	return sf, true
}

// hasKey reports whether the tenant already lists an entry with this key.
func (s *Service) hasKey(ctx context.Context, tenantID uuid.UUID, key string) bool {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return false
	}
	for _, img := range Read(t.Metadata) {
		if img.Key == key {
			return true
		}
	}
	return false
}

// linkShared lists a shared file in the tenant's Brand images without storing anything. raw, when
// known, gives the size; a picture below the kind's minimum side is refused as for an upload.
func (s *Service) linkShared(ctx context.Context, tenantID uuid.UUID, sf SharedFile, raw []byte, from origin, kind KindUpdate) (Image, error) {
	w, h := sf.Width, sf.Height
	if len(raw) > 0 {
		var err error
		if w, h, err = checkSize(raw, s.cfg.minSideOf(kind.Kind)); err != nil {
			return Image{}, err
		}
	}
	if s.hasKey(ctx, tenantID, sf.URL) {
		return Image{}, ErrDuplicate
	}
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return Image{}, err
	}
	if len(OfKind(t.Metadata, tenantID, kind.Kind)) >= s.cfg.maxOf(kind.Kind) {
		return Image{}, ErrFull
	}
	name := strings.TrimSpace(sf.Name)
	if name == "" {
		name = pictureFileName(sf.URL)
	}
	if len([]rune(name)) > 120 {
		name = string([]rune(name)[:120])
	}
	ct := sf.ContentType
	if ct == "" {
		ct = "image/jpeg"
	}
	img := Image{ID: uuid.NewString(), Key: sf.URL, ContentType: ct, Width: w, Height: h, Name: name,
		UploadedAt: s.nowFn().UTC().Format(time.RFC3339), Source: from.Source, Page: from.Page, Section: from.Section,
		Shared: sf.Source}
	aiMarks(&img, from.AI)
	linkedMarks(&img, from.Linked)
	if len(raw) > 0 {
		if hh, ok := dHash(raw); ok {
			img.Hash = formatHash(hh)
		}
	}
	kind.apply(&img, s.nowFn())
	n, err := s.appendImage(ctx, tenantID, img)
	if err == nil && n == 0 {
		err = ErrFull
		if img.LinkedID != "" && s.hasLinked(ctx, tenantID, img.LinkedID) {
			err = ErrDuplicate
		}
	}
	if err != nil {
		return Image{}, err
	}
	return img, nil
}

// stockKeyPart makes a provider id ("pexels:123") a safe key name ("pexels-123").
var stockKeyPart = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// sharedStock keeps a stock photo once at platform scope, by its provider id, and returns it as a
// shared file: the first tenant's use stores it, every later use (any tenant) links to it.
func (s *Service) sharedStock(ctx context.Context, link string, o LinkedOrigin) (SharedFile, []byte, error) {
	name := strings.Trim(stockKeyPart.ReplaceAllString(strings.TrimSpace(o.SourceID), "-"), "-.")
	if name == "" {
		return SharedFile{}, nil, ErrLinkedSource
	}
	key, err := s.store.Key(objectstore.Owner{TenantID: uuid.Nil.String()}, objectstore.TypeImages, "stock", name+".jpg")
	if err != nil {
		return SharedFile{}, nil, err
	}
	sf := SharedFile{Source: SharedStock, Name: linkedName(o), ContentType: "image/jpeg"}
	// Without a public https address (local storage) nothing can be shared: the caller copies.
	if !IsSharedKey(s.store.URL(key)) {
		return SharedFile{}, nil, nil
	}
	if ok, err := s.store.Exists(ctx, key); err == nil && ok {
		sf.URL = s.store.URL(key)
		data, _, gerr := s.store.Get(ctx, key)
		if gerr != nil {
			data = nil
		}
		return sf, data, nil
	}
	if s.web == nil {
		s.web = publicweb.Client(15*time.Second, 3)
	}
	raw, err := s.fetchImage(ctx, link)
	if err != nil {
		return SharedFile{}, nil, fmt.Errorf("fetch stock photo: %w", err)
	}
	if raw, err = s.fitPicture(raw); err != nil {
		return SharedFile{}, nil, fmt.Errorf("stock photo: %w", err)
	}
	up, err := objectstore.Prepare(raw, objectstore.TypeImages)
	if err != nil {
		return SharedFile{}, nil, err
	}
	if err := s.store.Put(ctx, key, up.Data, up.ContentType); err != nil {
		return SharedFile{}, nil, fmt.Errorf("%w: %v", errStore, err)
	}
	sf.URL, sf.ContentType = s.store.URL(key), up.ContentType
	if s.logger != nil {
		s.logger.Info("stock photo kept once at platform scope", zap.String("key", key))
	}
	return sf, up.Data, nil
}
