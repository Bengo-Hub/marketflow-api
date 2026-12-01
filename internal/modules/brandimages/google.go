package brandimages

import (
	"context"
	"errors"
	"strings"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
)

// Pictures Google made for a tenant's Performance Max campaigns (owner, 2026-12-01, plan M2).
// Google allows using content its AI tools generate outside its ecosystem
// (support.google.com/google-ads/answer/14150986, 14587068, read 2026-12-01), so a copy is kept
// here, tagged Made by Google with the campaign it came from. The optimiser copies them after the
// owner's Approve, or on its own when the tenant chose automatic (adsetup auto_google_images.go).

// AddFromGoogle stores one Google-made picture (JPEG or PNG bytes) as a KindGoogle image. A picture
// the tenant already has is never stored again (owner, 2026-12-01: no duplicates ever synced) and
// answers ErrDuplicate:
//   - the same Google asset id, checked here and again inside the saving UPDATE, so two runs at
//     once (the daily run and an Approve) cannot both add it;
//   - a picture that looks the same as any picture in Brand images (difference hash within
//     dupDistance), since Google's image extraction and enhancement reuse the business's own
//     website and library pictures under new asset ids.
func (s *Service) AddFromGoogle(ctx context.Context, tenantID uuid.UUID, data []byte, g GoogleOrigin) (View, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return View{}, err
	}
	have := ByKey(t.Metadata, tenantID)
	all := make([]Image, 0, len(have))
	for _, img := range have {
		if g.AssetID != "" && img.GoogleAssetID == g.AssetID {
			return View{}, ErrDuplicate
		}
		all = append(all, img)
	}
	if h, ok := dHash(data); ok && nearAny(h, s.existingHashes(ctx, all)) {
		return View{}, ErrDuplicate
	}
	up, err := objectstore.Prepare(data, MediaType)
	if err != nil {
		return View{}, err
	}
	up.FileName = "Made by Google " + g.AssetID
	return s.addKind(ctx, tenantID, up, origin{Google: &g}, KindUpdate{Kind: KindGoogle})
}

// DeleteGoogle removes the Google-made pictures with these ids (Undo of a copy); an id already gone
// is skipped.
func (s *Service) DeleteGoogle(ctx context.Context, tenantID uuid.UUID, ids []string) error {
	var errs []error
	for _, id := range ids {
		if err := s.Delete(ctx, tenantID, id); err != nil && !errors.Is(err, ErrNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// KeysWithGoogle is Keys with the Google-made pictures after the photos, for a plan that shares
// them with the Studio's Meta and TikTok ads and posts (adtier.CrossShare).
func KeysWithGoogle(meta map[string]any, tenantID uuid.UUID, n int) []string {
	out := Keys(meta, tenantID, n)
	for _, img := range OfKind(meta, tenantID, KindGoogle) {
		if n > 0 && len(out) >= n {
			break
		}
		out = append(out, img.Key)
	}
	return out
}

// Usage counts every kept picture of the tenant, their bytes and how many were added on day
// (YYYY-MM-DD, UTC), for the library limits (library.Guard.BrandImages).
func Usage(meta map[string]any, tenantID uuid.UUID, day string) (files int, bytes int64, today int) {
	for _, img := range Read(meta) {
		if !Owned(img.Key, tenantID) {
			continue
		}
		files++
		bytes += int64(img.Bytes)
		if strings.HasPrefix(img.UploadedAt, day) {
			today++
		}
	}
	return
}

// hasGoogleAsset reports whether the tenant's Brand images already list this Google asset id.
func (s *Service) hasGoogleAsset(ctx context.Context, tenantID uuid.UUID, assetID string) bool {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return false
	}
	for _, img := range ByKey(t.Metadata, tenantID) {
		if img.GoogleAssetID == assetID {
			return true
		}
	}
	return false
}
