package brandimages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/publicweb"
)

// Pictures the owner ticked from a provider's link that does not last (owner, 2026-12-03): a
// Facebook or Instagram picture (its CDN link is signed and expires after some days) and a stock
// photo. When such a picture is used by a poster, a video ad or a storyboard, a copy is kept here
// first, so the ad never depends on the provider's link. The copy is an ordinary photo: it counts
// toward the brand picture maximum and the plan's kept-file limits like an upload.

// Where a kept copy came from (Image.LinkedFrom).
const (
	LinkedSocial = "social"
	LinkedStock  = "stock"
)

// Credit is a stock photo's credit, kept with its copy: who took it, where, and under which licence.
type Credit struct {
	Photographer    string `json:"photographer,omitempty"`
	PhotographerURL string `json:"photographer_url,omitempty"`
	Provider        string `json:"provider"`
	PageURL         string `json:"page_url,omitempty"`
	Licence         string `json:"licence,omitempty"`
	LicenceURL      string `json:"licence_url,omitempty"`
}

// LinkedOrigin is what is known of a linked picture: where it came from, the provider's id for it
// (the copy is kept once per id), what it shows and a stock photo's credit.
type LinkedOrigin struct {
	From     string // LinkedSocial or LinkedStock
	SourceID string // "facebook:<path>", "pexels:123"
	Caption  string
	Credit   *Credit
}

// ErrLinkedSource is a linked picture without a kind or an id.
var ErrLinkedSource = errors.New("a linked picture needs its source and id")

// LinkedCopy returns the stored copy of a linked picture, if the tenant has one.
func LinkedCopy(meta map[string]any, tenantID uuid.UUID, sourceID string) (Image, bool) {
	if sourceID == "" {
		return Image{}, false
	}
	for _, img := range Read(meta) {
		if img.LinkedID == sourceID && Usable(img.Key, tenantID) {
			return img, true
		}
	}
	return Image{}, false
}

// KeepLinked stores a copy of the linked picture at link and returns its key. A picture already
// kept (the same source id) is not fetched again: its key is returned. The fetch goes through the
// public-only web client and the stored copy through the same checks as an upload (size, plan
// limits, the photo maximum).
func (s *Service) KeepLinked(ctx context.Context, tenantID uuid.UUID, link string, o LinkedOrigin) (string, error) {
	if o.From == "" || strings.TrimSpace(o.SourceID) == "" {
		return "", ErrLinkedSource
	}
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if img, ok := LinkedCopy(t.Metadata, tenantID, o.SourceID); ok {
		return img.Key, nil
	}
	if !s.store.Enabled() {
		return "", ErrUnavailable
	}
	// A shared file (pool, official, featured) is linked, never copied; a stock photo is kept once at
	// platform scope by its provider id and linked by every business that uses it (shared.go).
	if sf, ok := s.sharedFor(ctx, link, nil); ok {
		return s.keptLink(ctx, tenantID, sf, nil, o)
	}
	if o.From == LinkedStock {
		if sf, data, err := s.sharedStock(ctx, link, o); err == nil && IsSharedKey(sf.URL) {
			return s.keptLink(ctx, tenantID, sf, data, o)
		} else if err != nil {
			return "", err
		}
	}
	if s.web == nil {
		s.web = publicweb.Client(15*time.Second, 3)
	}
	raw, err := s.fetchImage(ctx, link)
	if err != nil {
		return "", fmt.Errorf("fetch linked picture: %w", err)
	}
	raw, err = s.fitPicture(raw)
	if err != nil {
		return "", fmt.Errorf("linked picture: %w", err)
	}
	up, err := objectstore.Prepare(raw, MediaType)
	if err != nil {
		return "", err
	}
	up.FileName = linkedName(o)
	img, err := s.addImage(ctx, tenantID, up, origin{Linked: &o}, KindUpdate{Kind: KindPhoto})
	if errors.Is(err, ErrDuplicate) {
		// Two uses at once: the other one kept it first, and the saving UPDATE refused a second copy.
		if t, terr := s.db.Tenant.Get(ctx, tenantID); terr == nil {
			if have, ok := LinkedCopy(t.Metadata, tenantID, o.SourceID); ok {
				return have.Key, nil
			}
		}
	}
	if err != nil {
		return "", err
	}
	return img.Key, nil
}

// keptLink lists a shared file as the tenant's kept picture and returns its key (the shared
// address); a use racing this one that listed it first wins.
func (s *Service) keptLink(ctx context.Context, tenantID uuid.UUID, sf SharedFile, raw []byte, o LinkedOrigin) (string, error) {
	img, err := s.linkShared(ctx, tenantID, sf, raw, origin{Linked: &o}, KindUpdate{Kind: KindPhoto})
	if errors.Is(err, ErrDuplicate) {
		return sf.URL, nil // already listed, by id or by address
	}
	if err != nil {
		return "", err
	}
	return img.Key, nil
}

// hasLinked reports whether the tenant already lists a copy with this provider id.
func (s *Service) hasLinked(ctx context.Context, tenantID uuid.UUID, id string) bool {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return false
	}
	_, ok := LinkedCopy(t.Metadata, tenantID, id)
	return ok
}

// linkedName is a kept copy's file name, plain words for the Brand images page.
func linkedName(o LinkedOrigin) string {
	switch {
	case o.From == LinkedStock && o.Credit != nil && o.Credit.Photographer != "":
		return "Stock photo by " + o.Credit.Photographer
	case o.From == LinkedStock:
		return "Stock photo"
	case strings.HasPrefix(o.SourceID, "instagram:"):
		return "From Instagram"
	default:
		return "From Facebook"
	}
}

// linkedMarks applies a linked origin to a new image.
func linkedMarks(img *Image, o *LinkedOrigin) {
	if o == nil {
		return
	}
	img.LinkedFrom, img.LinkedID, img.Credit = o.From, o.SourceID, o.Credit
	caption := strings.TrimSpace(o.Caption)
	if len([]rune(caption)) > 300 {
		caption = string([]rune(caption)[:300])
	}
	img.Caption = caption
}

// sameLinkedJSON is the containment value the saving UPDATE refuses when the id is listed already.
func sameLinkedJSON(id string) []byte {
	b, _ := json.Marshal([]map[string]string{{"linked_id": id}})
	return b
}
