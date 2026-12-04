package brandimages

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Device uploads as generation inputs (owner, 2026-12-03): a picture uploaded from a phone or
// laptop and used to make an ad is removed once the tenant's uploads fill the plan's recycle
// level (creative input_recycle.go), oldest use first, unless the owner keeps it. Pictures from
// the website, Google, AI, a linked social or stock picture, logos and screenshots are never
// recycled.

// DeviceUpload reports a picture the owner uploaded from a device (not from the website, Google,
// AI or a linked picture), that is not a logo or a screenshot.
func DeviceUpload(img Image) bool {
	return img.Source == "" && img.MadeBy == "" && img.LinkedFrom == "" && img.Kind == KindPhoto && !LooksLikeLogo(img)
}

// MarkUsed records that a finished ad used these pictures (by key); only device uploads are
// marked. It returns how many were marked.
func (s *Service) MarkUsed(ctx context.Context, tenantID uuid.UUID, keys []string) (int, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	now := s.nowFn().UTC().Format(time.RFC3339)
	n := 0
	for _, img := range Read(t.Metadata) {
		if !want[img.Key] || !Owned(img.Key, tenantID) || !DeviceUpload(img) {
			continue
		}
		img.UsedAt = now
		if _, err := s.replaceImage(ctx, tenantID, img, img.Kind); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// SetKeep marks a picture to keep whatever the space, or lets it be recycled again.
func (s *Service) SetKeep(ctx context.Context, tenantID uuid.UUID, id string, keep bool) (View, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return View{}, err
	}
	for _, img := range Read(t.Metadata) {
		if img.ID != id || !Owned(img.Key, tenantID) {
			continue
		}
		img.Keep = keep
		if _, err := s.replaceImage(ctx, tenantID, img, img.Kind); err != nil {
			return View{}, err
		}
		return s.view(img), nil
	}
	return View{}, ErrNotFound
}
