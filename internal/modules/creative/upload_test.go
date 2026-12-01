package creative

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

func TestFormatForPicksTheNearestShape(t *testing.T) {
	for _, c := range []struct {
		w, h int
		want string
	}{
		{1920, 1080, "1920x1080"}, {3840, 2160, "1920x1080"}, {1080, 1920, "1080x1920"},
		{1440, 1440, "1080x1080"}, {1080, 1350, "1080x1350"}, {1200, 1600, "1080x1350"}, {0, 0, "1080x1920"},
	} {
		if got := formatFor(c.w, c.h); got != c.want {
			t.Errorf("formatFor(%d,%d) = %s, want %s", c.w, c.h, got, c.want)
		}
	}
}

// Without the file store an upload cannot start; it says so instead of failing later.
func TestStartUploadNeedsTheStore(t *testing.T) {
	s := NewService(nil, zap.NewNop())
	_, err := s.StartUpload(context.Background(), uuid.New(), nil, UploadInput{Title: "x", ContentType: "video/mp4", Size: 10})
	if !errors.Is(err, ErrFilesUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.CompleteUpload(context.Background(), uuid.New(), uuid.New(), nil); !errors.Is(err, ErrFilesUnavailable) {
		t.Fatalf("complete err = %v", err)
	}
}
