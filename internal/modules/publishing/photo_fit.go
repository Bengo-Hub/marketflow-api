package publishing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/sync/singleflight"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
)

// Auto-fit to 4:5 for Instagram (owner, 2026-12-05). Instagram takes pictures from 4:5 portrait to
// 1.91:1 landscape. A poster outside that range (a 9:16 story poster, a wide banner) goes to
// Instagram as a copy on an allowed canvas: 1080x1350 for a tall poster, 1080x566 (1.91:1) for a
// wide one. The poster sits whole and centred, nothing cropped, and the empty bands are a softly
// blurred, darkened stretch of the poster's own edges (its average colour when an edge is too thin
// to stretch). Other platforms keep the original. The copy is a rendition asset of the version
// (metadata source_asset_id and format, like the 9:16 video copy in reframe.go), made once per
// poster in Go here and shared by retries. It is best effort: a copy that cannot be made leaves
// the post as it was, and the preflight refuses it with the plain reason.

// Instagram's picture aspect range (content publishing guide, image specifications).
const (
	igMinRatio = 0.8
	igMaxRatio = 1.91
)

// FitFormat marks an Instagram fit copy in a rendition's metadata.format.
const FitFormat = "ig_fit"

// fitWidth is the width of every fit canvas.
const fitWidth = 1080

// instagramFits reports whether a w x h picture is inside Instagram's range (a little slack for
// rounding, as the preflight allows).
func instagramFits(w, h int) bool {
	if w <= 0 || h <= 0 {
		return true // unknown size: the preflight cannot judge it either
	}
	r := float64(w) / float64(h)
	return r >= igMinRatio-0.01 && r <= igMaxRatio+0.01
}

// fitCanvas is the canvas a picture outside Instagram's range is laid on.
func fitCanvas(w, h int) (int, int) {
	if float64(w)/float64(h) < igMinRatio {
		return fitWidth, fitWidth * 5 / 4 // 1080x1350
	}
	// 1080 / 1.91 is 565.4; 566 rows keep the ratio just inside Instagram's 1.91:1 edge.
	return fitWidth, int(math.Ceil(float64(fitWidth) / igMaxRatio))
}

// AsPostedPhoto is the picture as the platform will get it: a poster outside Instagram's range goes
// to Instagram as its fit copy (a JPEG on the fit canvas) when copies can be made. The checks
// before scheduling judge this, not the source.
func AsPostedPhoto(platform string, v Video, canFit bool) Video {
	if canFit && platform == Instagram && !instagramFits(v.Width, v.Height) {
		v.Width, v.Height = fitCanvas(v.Width, v.Height)
		v.URL = "fit.jpg"
	}
	return v
}

// postedAs is AsPosted for a video and AsPostedPhoto for a picture.
func postedAs(platform string, v Video, media string, canReframe, canFit bool) Video {
	if media == MediaPhoto {
		return AsPostedPhoto(platform, v, canFit)
	}
	return AsPosted(platform, v, canReframe)
}

// fitPicture lays src whole and centred on a w x h canvas, the bands filled from its edges.
func fitPicture(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	scale := min(float64(w)/float64(sw), float64(h)/float64(sh))
	pw, ph := max(1, int(float64(sw)*scale+0.5)), max(1, int(float64(sh)*scale+0.5))
	pw, ph = min(pw, w), min(ph, h)
	x0, y0 := (w-pw)/2, (h-ph)/2
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	avg := averageColour(src)
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: avg}, image.Point{}, draw.Src)

	// The bands: a thin strip of the poster's own edge, stretched over the band, blurred and darkened.
	tall := pw < w
	const strip = 0.04 // 4% of the poster's side
	band := func(to image.Rectangle, from image.Rectangle) {
		if to.Empty() || from.Dx() < 1 || from.Dy() < 1 {
			return // too thin: the average colour stays
		}
		soft := blurred(src, from, to.Dx(), to.Dy())
		draw.Draw(dst, to, soft, image.Point{}, draw.Src)
	}
	if tall {
		sx := max(1, int(float64(sw)*strip))
		band(image.Rect(0, 0, x0, h), image.Rect(b.Min.X, b.Min.Y, b.Min.X+sx, b.Max.Y))
		band(image.Rect(x0+pw, 0, w, h), image.Rect(b.Max.X-sx, b.Min.Y, b.Max.X, b.Max.Y))
	} else {
		sy := max(1, int(float64(sh)*strip))
		band(image.Rect(0, 0, w, y0), image.Rect(b.Min.X, b.Min.Y, b.Max.X, b.Min.Y+sy))
		band(image.Rect(0, y0+ph, w, h), image.Rect(b.Min.X, b.Max.Y-sy, b.Max.X, b.Max.Y))
	}
	xdraw.CatmullRom.Scale(dst, image.Rect(x0, y0, x0+pw, y0+ph), src, b, draw.Src, nil)
	return dst
}

// blurred stretches the from part of src to w x h, softly blurred (scaled down to a few pixels and
// back up) and darkened to 60%.
func blurred(src image.Image, from image.Rectangle, w, h int) *image.RGBA {
	sw, sh := max(1, w/24), max(1, h/24)
	small := image.NewRGBA(image.Rect(0, 0, sw, sh))
	xdraw.ApproxBiLinear.Scale(small, small.Bounds(), src, from, draw.Src, nil)
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.BiLinear.Scale(out, out.Bounds(), small, small.Bounds(), draw.Src, nil)
	for i := 0; i < len(out.Pix); i += 4 {
		out.Pix[i] = uint8(int(out.Pix[i]) * 6 / 10)
		out.Pix[i+1] = uint8(int(out.Pix[i+1]) * 6 / 10)
		out.Pix[i+2] = uint8(int(out.Pix[i+2]) * 6 / 10)
		out.Pix[i+3] = 0xff
	}
	return out
}

// averageColour is the picture's mean colour, darkened like the bands, from a sample grid.
func averageColour(src image.Image) color.RGBA {
	b := src.Bounds()
	var r, g, bl, n uint64
	stepX, stepY := max(1, b.Dx()/32), max(1, b.Dy()/32)
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		for x := b.Min.X; x < b.Max.X; x += stepX {
			cr, cg, cb, _ := src.At(x, y).RGBA()
			r, g, bl, n = r+uint64(cr>>8), g+uint64(cg>>8), bl+uint64(cb>>8), n+1
		}
	}
	if n == 0 {
		return color.RGBA{A: 0xff}
	}
	return color.RGBA{R: uint8(r / n * 6 / 10), G: uint8(g / n * 6 / 10), B: uint8(bl / n * 6 / 10), A: 0xff}
}

// fitJPEG decodes a poster, lays it on its fit canvas and encodes a JPEG (no EXIF: the pixels are
// written fresh). It refuses a canvas over 10000 pixels a side or 40 megapixels before decoding.
func fitJPEG(data []byte) ([]byte, int, int, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 10000 || cfg.Height > 10000 || cfg.Width*cfg.Height > 40_000_000 {
		return nil, 0, 0, fmt.Errorf("the poster is too large to fit (%dx%d)", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	w, h := fitCanvas(cfg.Width, cfg.Height)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, fitPicture(img, w, h), &jpeg.Options{Quality: 90}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), w, h, nil
}

// PictureStore is what the fitter needs of the object store (httpware objectstore.Store).
type PictureStore interface {
	Get(ctx context.Context, ref string) ([]byte, string, error)
	Put(ctx context.Context, key string, data []byte, contentType string) error
	Key(owner objectstore.Owner, mediaType string, parts ...string) (string, error)
	URL(ref string) string
}

// PhotoFitter gives a poster's Instagram fit copy.
type PhotoFitter interface {
	ForInstagram(ctx context.Context, tenantID, assetID string) (Video, string, error)
}

// photoFitTimeout bounds making one copy (download, draw, store).
const photoFitTimeout = 30 * time.Second

// creativeDrafts is the media type poster files live under (creative.TypeCreativeDrafts).
const creativeDrafts = "creative-drafts"

// EntPhotoFitter keeps each fit copy as a rendition asset of the poster's version.
type EntPhotoFitter struct {
	DB    *ent.Client
	Store PictureStore
	group singleflight.Group
}

// ForInstagram returns the poster's fit copy and its asset id, making it the first time.
func (f *EntPhotoFitter) ForInstagram(ctx context.Context, tenantID, assetID string) (Video, string, error) {
	tid, err := uuid.Parse(tenantID)
	if err != nil {
		return Video{}, "", fmt.Errorf("fit: tenant id: %w", err)
	}
	aid, err := uuid.Parse(assetID)
	if err != nil {
		return Video{}, "", fmt.Errorf("fit: asset id: %w", err)
	}
	out, err, _ := f.group.Do(assetID+":"+FitFormat, func() (any, error) {
		ctx, cancel := context.WithTimeout(ctx, photoFitTimeout)
		defer cancel()
		return f.fit(ctx, tid, aid)
	})
	if err != nil {
		return Video{}, "", err
	}
	row := out.(*ent.CreativeAsset)
	return videoOf(row), row.ID.String(), nil
}

func (f *EntPhotoFitter) fit(ctx context.Context, tid, aid uuid.UUID) (*ent.CreativeAsset, error) {
	src, err := f.DB.CreativeAsset.Query().
		Where(creativeasset.IDEQ(aid), creativeasset.TenantIDEQ(tid), creativeasset.PurgedAtIsNil()).Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("the poster for this post no longer exists")
	}
	got, err := f.DB.CreativeAsset.Query().
		Where(creativeasset.TenantIDEQ(tid), creativeasset.VersionIDEQ(src.VersionID), creativeasset.KindEQ(KindRendition),
			creativeasset.PurgedAtIsNil(),
			func(s *sql.Selector) {
				s.Where(sql.And(
					sqljson.ValueEQ(creativeasset.FieldMetadata, src.ID.String(), sqljson.Path("source_asset_id")),
					sqljson.ValueEQ(creativeasset.FieldMetadata, FitFormat, sqljson.Path("format")),
				))
			}).
		Order(ent.Desc(creativeasset.FieldCreatedAt)).First(ctx)
	if err == nil {
		return got, nil
	}
	if !ent.IsNotFound(err) {
		return nil, err
	}
	if f.Store == nil {
		return nil, fmt.Errorf("pictures cannot be fitted here")
	}
	data, _, err := f.Store.Get(ctx, src.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("reading the poster: %w", err)
	}
	pic, w, h, err := fitJPEG(data)
	if err != nil {
		return nil, fmt.Errorf("fitting the poster for Instagram: %w", err)
	}
	key, err := f.Store.Key(objectstore.Owner{TenantID: tid.String()}, creativeDrafts, "posters", src.VersionID.String()+"-"+src.ID.String()[:8]+"-ig.jpg")
	if err != nil {
		return nil, err
	}
	if err := f.Store.Put(ctx, key, pic, "image/jpeg"); err != nil {
		return nil, fmt.Errorf("storing the Instagram copy: %w", err)
	}
	sum := sha256.Sum256(pic)
	c := f.DB.CreativeAsset.Create().
		SetTenantID(tid).SetVersionID(src.VersionID).SetKind(KindRendition).
		SetStorageKey(key).SetURL(f.Store.URL(key)).SetBytes(int64(len(pic))).
		SetWidth(w).SetHeight(h).SetSha256(hex.EncodeToString(sum[:])).
		SetMetadata(map[string]any{"source_asset_id": src.ID.String(), "format": FitFormat})
	// The copy lives and goes with its poster.
	if src.ExpiresAt != nil {
		c.SetExpiresAt(*src.ExpiresAt)
	}
	return c.Save(ctx)
}
