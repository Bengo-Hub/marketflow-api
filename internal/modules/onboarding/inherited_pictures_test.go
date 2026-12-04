package onboarding

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// The brand pictures step counts the shared pictures a business inherits (a Forever business's
// featured, pool and official pictures) with its own, so it ticks itself at the minimum.
func TestBrandPicturesCountInheritedShared(t *testing.T) {
	s := NewService(nil, nil, nil, nil, nil, "", zap.NewNop()).WithBrandImagesMin(3)
	tid := uuid.New()
	own := map[string]any{"brand_images": []any{
		map[string]any{"id": "1", "key": "marketflow/" + tid.String() + "/brand-images/2026/12/a.jpg"},
	}}
	tn := &ent.Tenant{ID: tid, BusinessType: "flp"}
	if n := s.brandPictures(context.Background(), tn, own); n != 1 {
		t.Fatalf("own only = %d", n)
	}
	s.WithInheritedPictures(func(context.Context, *ent.Tenant) int { return 7 })
	if n := s.brandPictures(context.Background(), tn, own); n != 8 || n < s.minBrandImages {
		t.Fatalf("with inherited = %d", n)
	}
}
