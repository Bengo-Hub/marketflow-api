package brandimages

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"sync"
	"testing"

	"github.com/Bengo-Hub/httpware/objectstore"
	"go.uber.org/zap"
)

// picture draws a distinct 1200 x 1200 scene per seed (random blocks), so different seeds have
// difference hashes far apart and the same seed is the same picture.
func picture(t *testing.T, seed int64) []byte {
	t.Helper()
	r := rand.New(rand.NewSource(seed))
	img := image.NewRGBA(image.Rect(0, 0, 1200, 1200))
	for by := 0; by < 1200; by += 100 {
		for bx := 0; bx < 1200; bx += 100 {
			c := color.RGBA{R: uint8(r.Intn(256)), G: uint8(r.Intn(256)), B: uint8(r.Intn(256)), A: 255}
			for y := by; y < by+100; y++ {
				for x := bx; x < bx+100; x++ {
					img.Set(x, y, c)
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Google-made pictures are never kept twice (owner, 2026-12-01): not the same Google asset, not a
// picture that looks the same under another asset id, and not when several saves race.
func TestAddFromGoogleNeverDuplicates(t *testing.T) {
	db := openDB(t)
	tid := seedTenant(t, db)
	ctx := context.Background()
	store, err := objectstore.New("marketflow", objectstore.Config{LocalRoot: t.TempDir(), LocalURLBase: "http://localhost/media"})
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(db, store, DefaultConfig(), zap.NewNop())
	count := func() int {
		tn := db.Tenant.GetX(ctx, tid)
		return len(OfKind(tn.Metadata, tid, KindGoogle))
	}

	a := picture(t, 1)
	if _, err := s.AddFromGoogle(ctx, tid, a, GoogleOrigin{AssetID: "A", CampaignID: "1"}); err != nil {
		t.Fatalf("first copy: %v", err)
	}
	if _, err := s.AddFromGoogle(ctx, tid, a, GoogleOrigin{AssetID: "A", CampaignID: "1"}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("same asset again = %v, want ErrDuplicate", err)
	}
	// Google reuses a picture under a new asset id (image extraction, another asset group).
	if _, err := s.AddFromGoogle(ctx, tid, a, GoogleOrigin{AssetID: "B", CampaignID: "2"}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("same picture, new asset id = %v, want ErrDuplicate", err)
	}
	if _, err := s.AddFromGoogle(ctx, tid, picture(t, 2), GoogleOrigin{AssetID: "C", CampaignID: "1"}); err != nil {
		t.Fatalf("a different picture: %v", err)
	}
	if n := count(); n != 2 {
		t.Fatalf("google pictures = %d, want 2", n)
	}

	// Eight saves of one new asset at once: exactly one is kept.
	d := picture(t, 3)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, dup := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.AddFromGoogle(ctx, tid, d, GoogleOrigin{AssetID: "D", CampaignID: "1"})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrDuplicate):
				dup++
			default:
				t.Errorf("racing save: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || dup != 7 {
		t.Fatalf("racing saves kept %d and refused %d, want 1 and 7", ok, dup)
	}
	if n := count(); n != 3 {
		t.Fatalf("google pictures after the race = %d, want 3", n)
	}
}
