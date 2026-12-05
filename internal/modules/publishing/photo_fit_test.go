package publishing

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// halves is a w x h picture, green on the first half and red on the second (left and right when
// split is vertical, top and bottom otherwise).
func halves(w, h int, vertical bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			first := (vertical && x < w/2) || (!vertical && y < h/2)
			if first {
				img.Set(x, y, color.RGBA{G: 255, A: 255})
			} else {
				img.Set(x, y, color.RGBA{R: 255, A: 255})
			}
		}
	}
	return img
}

func near(t *testing.T, img image.Image, x, y int, want color.RGBA, what string) {
	t.Helper()
	r, g, b, _ := img.At(x, y).RGBA()
	d := func(a uint32, w uint8) int { return int(a>>8) - int(w) }
	if abs(d(r, want.R)) > 30 || abs(d(g, want.G)) > 30 || abs(d(b, want.B)) > 30 {
		t.Errorf("%s at (%d,%d) = %d,%d,%d, want about %v", what, x, y, r>>8, g>>8, b>>8, want)
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func TestFitCanvasAndShapes(t *testing.T) {
	for _, c := range []struct {
		w, h   int
		fits   bool
		cw, ch int
	}{
		{1080, 1920, false, 1080, 1350}, {1080, 1350, true, 0, 0}, {1080, 1080, true, 0, 0},
		{1910, 1000, true, 0, 0}, {3000, 1000, false, 1080, 566}, {0, 0, true, 0, 0},
	} {
		if got := instagramFits(c.w, c.h); got != c.fits {
			t.Errorf("%dx%d fits = %v", c.w, c.h, got)
		}
		if !c.fits {
			if w, h := fitCanvas(c.w, c.h); w != c.cw || h != c.ch {
				t.Errorf("%dx%d canvas = %dx%d", c.w, c.h, w, h)
			}
		}
	}
}

// A tall poster sits whole in the middle of a 4:5 canvas with darkened bands from its own edges;
// a wide one in the middle of a 1.91:1 canvas.
func TestFitPictureKeepsThePosterWhole(t *testing.T) {
	tall := fitPicture(halves(400, 1600, true), 1080, 1350) // scaled to 338x1350, from x 371
	near(t, tall, 371+10, 675, color.RGBA{G: 255}, "poster left edge")
	near(t, tall, 371+337-10, 675, color.RGBA{R: 255}, "poster right edge")
	near(t, tall, 371+168-20, 10, color.RGBA{G: 255}, "poster top, uncropped")
	near(t, tall, 371+168+20, 1340, color.RGBA{R: 255}, "poster bottom, uncropped")
	near(t, tall, 100, 675, color.RGBA{G: 153}, "left band, darkened green")
	near(t, tall, 1000, 675, color.RGBA{R: 153}, "right band, darkened red")

	wide := fitPicture(halves(1600, 200, false), 1080, 566) // scaled to 1080x135, from y 215
	near(t, wide, 540, 215+10, color.RGBA{G: 255}, "poster top")
	near(t, wide, 540, 215+124, color.RGBA{R: 255}, "poster bottom")
	near(t, wide, 5, 215+30, color.RGBA{G: 255}, "poster left end, uncropped")
	near(t, wide, 540, 50, color.RGBA{G: 153}, "top band")
	near(t, wide, 540, 520, color.RGBA{R: 153}, "bottom band")
}

// The checks before scheduling judge the fit copy: a 9:16 poster passes for Instagram when copies
// can be made, and keeps the plain refusal when they cannot; other platforms keep the original.
func TestPreflightPassesATallPosterForInstagram(t *testing.T) {
	poster := Video{URL: "https://media.example.com/p.jpg", Width: 1080, Height: 1920}
	post := Post{Media: MediaPhoto, Caption: "Weekend offer"}
	scopes := specs[Instagram].RequiredScopes
	if p := Preflight(Instagram, postedAs(Instagram, poster, MediaPhoto, false, true), post, scopes, 0); len(p) != 0 {
		t.Fatalf("with fit: %v", p)
	}
	if p := Preflight(Instagram, postedAs(Instagram, poster, MediaPhoto, false, false), post, scopes, 0); len(p) == 0 {
		t.Fatal("without fit the shape must be refused")
	}
	if got := AsPostedPhoto(Facebook, poster, true); got != poster {
		t.Fatalf("facebook keeps the original: %+v", got)
	}
}

// The creative package registers creative-drafts in the api and worker binaries; this package's
// tests do not import it, so they register the same type.
func init() {
	if _, ok := objectstore.Lookup(creativeDrafts); !ok {
		objectstore.Register(objectstore.MediaType{Name: creativeDrafts, Public: true, MaxBytes: 15 << 20,
			Allowed: []string{"image/jpeg", "image/png"}, CacheControl: "public, max-age=300"})
	}
}

// The fit copy is made once (a JPEG on the 4:5 canvas, a rendition of the poster) and reused.
func TestPhotoFitterMakesTheCopyOnce(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	t.Cleanup(func() {
		_, _ = db.CreativeAsset.Delete().Where(creativeasset.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantIDEQ(tid)).Exec(ctx)
	})
	store, err := objectstore.New("marketflow", objectstore.Config{LocalRoot: t.TempDir(), LocalURLBase: "http://localhost/media"})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, halves(540, 960, true)); err != nil {
		t.Fatal(err)
	}
	key, err := store.Key(objectstore.Owner{TenantID: tid.String()}, creativeDrafts, "posters", "p.png")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, key, buf.Bytes(), "image/png"); err != nil {
		t.Fatal(err)
	}
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Poster").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("poster").
		SetFormat("1080x1920").SetStatus("approved").SaveX(ctx)
	a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("image").SetStorageKey(key).
		SetURL(store.URL(key)).SetWidth(540).SetHeight(960).SaveX(ctx)

	f := &EntPhotoFitter{DB: db, Store: store}
	got, id, err := f.ForInstagram(ctx, tid.String(), a.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if got.Width != 1080 || got.Height != 1350 {
		t.Fatalf("copy %dx%d", got.Width, got.Height)
	}
	if p := Preflight(Instagram, got, Post{Media: MediaPhoto}, specs[Instagram].RequiredScopes, 0); len(p) != 0 {
		t.Fatalf("the copy must pass: %v", p)
	}
	row := db.CreativeAsset.GetX(ctx, uuid.MustParse(id))
	if row.Kind != KindRendition || row.Metadata["format"] != FitFormat || row.Metadata["source_asset_id"] != a.ID.String() {
		t.Fatalf("rendition %+v", row)
	}
	data, _, err := store.Get(ctx, row.StorageKey)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil || img.Bounds().Dx() != 1080 || img.Bounds().Dy() != 1350 {
		t.Fatalf("stored copy %v %v", img.Bounds(), err)
	}
	if _, again, err := f.ForInstagram(ctx, tid.String(), a.ID.String()); err != nil || again != id {
		t.Fatalf("reuse: %s %v", again, err)
	}
	if n := db.CreativeAsset.Query().Where(creativeasset.TenantIDEQ(tid), creativeasset.KindEQ(KindRendition)).CountX(ctx); n != 1 {
		t.Fatalf("%d copies", n)
	}
}
