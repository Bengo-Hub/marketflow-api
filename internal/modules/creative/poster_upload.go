package creative

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"path/filepath"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// A premade poster (owner, 2026-12-05): "Upload a video or poster" takes a picture the owner made
// elsewhere (Canva, a designer, a phone) for use "post". The browser sends it straight to the
// bucket like a video, then CompleteUpload runs the shared objectstore Prepare on it (the bytes are
// sniffed, scanned, EXIF and anything appended dropped, the longest edge sized for social feeds),
// stores it as the version's poster picture (JPEG: Instagram takes no other picture type) and
// deletes the original. The version is a poster in the Studio, posted like any made poster.

// TypePosterSources is the private media type of an uploaded poster's original, kept only until
// CompleteUpload has prepared it. Its size limit is the shared images type's, so a poster upload
// takes exactly what an image upload anywhere on the platform takes.
const TypePosterSources = "poster-sources"

// posterSideMax is the longest edge an uploaded poster is stored at: Instagram shows pictures up
// to 1440 pixels wide and Facebook's feed less, so a larger file only costs storage and upload time.
const posterSideMax = 1440

// posterJPEGQuality is the stored poster's JPEG quality (text on a poster stays sharp).
const posterJPEGQuality = 90

// posterTypes are the picture types a poster upload takes.
var posterTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

func init() {
	maxBytes := int64(5 << 20)
	if t, ok := objectstore.Lookup(objectstore.TypeImages); ok {
		maxBytes = t.MaxBytes
	}
	objectstore.Register(objectstore.MediaType{
		Name:     TypePosterSources,
		MaxBytes: maxBytes,
		Allowed:  []string{"image/jpeg", "image/png", "image/webp"},
		Image:    true,
		MaxSide:  posterSideMax,
		// The picture is scanned the way a public image upload is: a scanner outage never
		// blocks a post, and the ops alert says so.
		Scan: objectstore.ScanFailOpen,
	})
}

// PosterUploadMaxBytes is the largest poster picture that can be uploaded.
func PosterUploadMaxBytes() int64 {
	if t, ok := objectstore.Lookup(TypePosterSources); ok {
		return t.MaxBytes
	}
	return 5 << 20
}

// isImageUpload reports an upload of a picture rather than a video.
func isImageUpload(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "image/")
}

// startPosterUpload makes a poster upload's brief and version (kind poster, status uploading) and
// the one link to send the picture to.
func (s *Service) startPosterUpload(ctx context.Context, tenantID uuid.UUID, createdBy *uuid.UUID, in UploadInput) (*UploadTicket, error) {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(in.ContentType, ";", 2)[0]))
	if !posterTypes[ct] {
		return nil, fmt.Errorf("%w: a poster is a JPEG, PNG or WebP picture", ErrInvalid)
	}
	if in.Use == "" {
		in.Use = "post"
	}
	if in.Use != "post" {
		return nil, fmt.Errorf("%w: a picture can be uploaded to post it; for an ad scene or a testimonial upload a video", ErrInvalid)
	}
	max := PosterUploadMaxBytes()
	if in.Size <= 0 || in.Size > max {
		return nil, fmt.Errorf("%w: a poster of up to %d MB can be uploaded; save it smaller and try again", ErrInvalid, max>>20)
	}
	ext := strings.ToLower(filepath.Ext(in.Filename))
	if ext == "" {
		ext = ".jpg"
	}
	key, err := s.uploads.NewKey(objectstore.Owner{TenantID: tenantID.String()}, TypePosterSources, ext)
	if err != nil {
		return nil, err
	}
	up, err := s.uploads.UploadURL(ctx, key, ct, uploadLinkTTL)
	if err != nil {
		return nil, err
	}
	b, err := s.db.CreativeBrief.Create().SetTenantID(tenantID).SetTitle(in.Title).SetNillableCreatedBy(createdBy).
		SetMetadata(map[string]any{"source": SourceUpload, "use": in.Use}).Save(ctx)
	if err != nil {
		return nil, err
	}
	meta := map[string]any{"source": SourceUpload, "source_key": key, "use": in.Use, "source_bytes": in.Size, "media": "image"}
	v, err := s.db.CreativeVersion.Create().SetTenantID(tenantID).SetBriefID(b.ID).SetVersionNo(1).
		SetKind(KindPoster).SetTier("standard").SetFormat(formatFor(in.Width, in.Height)).
		SetStatus(StatusUploading).SetCopy(map[string]any{}).SetMetadata(meta).Save(ctx)
	if err != nil {
		return nil, err
	}
	return &UploadTicket{VersionID: v.ID.String(), BriefID: b.ID.String(), URL: up.URL, Headers: up.Headers}, nil
}

// posterRefused is the sentence a failed poster upload shows.
const posterRefused = "the file is not a picture we can post, or it is too big; save it as a JPEG or PNG and upload it again"

// completePosterUpload prepares the sent picture, stores it as the version's poster and deletes the
// original. Nothing is charged: posting it is what costs credits on plans without it (charge in
// publishing/upload_charge.go).
func (s *Service) completePosterUpload(ctx context.Context, v *ent.CreativeVersion) (*ent.CreativeVersion, error) {
	key := str(v.Metadata["source_key"])
	meta := copyMap(v.Metadata)
	fail := func(reason string) error {
		_, _ = s.db.CreativeVersion.Update().Where(creativeversion.ID(v.ID), creativeversion.StatusEQ(StatusUploading)).
			SetStatus(StatusFailed).SetError(reason).SetMetadata(meta).Save(ctx)
		return fmt.Errorf("%w: %s", ErrInvalid, reason)
	}
	// VerifyUpload deletes a file that breaks the type's rules (size, sniffed type).
	if _, err := s.uploads.VerifyUpload(ctx, key); err != nil {
		if objectstore.IsUploadError(err) {
			return nil, fail(posterRefused)
		}
		return nil, err
	}
	raw, _, err := s.uploads.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	up, err := objectstore.Prepare(raw, TypePosterSources)
	if err != nil {
		s.deleteOriginal(ctx, key)
		if objectstore.IsUploadError(err) {
			return nil, fail(posterRefused)
		}
		return nil, err
	}
	pic, w, h, err := posterJPEG(up.Data)
	if err != nil {
		s.deleteOriginal(ctx, key)
		return nil, fail(posterRefused)
	}
	out, err := s.uploads.Key(objectstore.Owner{TenantID: v.TenantID.String()}, TypeCreativeDrafts, "posters", v.ID.String()+".jpg")
	if err != nil {
		return nil, err
	}
	if err := s.uploads.Put(ctx, out, pic, "image/jpeg"); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(pic)
	meta["source_bytes"] = int64(len(raw))
	if up.Scan.Status != "" {
		meta["scan_status"] = up.Scan.Status
	}
	err = withTx(ctx, s.db, func(tx *ent.Tx) error {
		n, err := tx.CreativeVersion.Update().Where(creativeversion.ID(v.ID), creativeversion.StatusEQ(StatusUploading)).
			SetStatus(StatusReady).SetFormat(formatFor(w, h)).SetMetadata(meta).ClearError().Save(ctx)
		if err != nil || n == 0 {
			if err == nil {
				err = fmt.Errorf("%w: this upload was already finished", ErrConflict)
			}
			return err
		}
		return tx.CreativeAsset.Create().
			SetTenantID(v.TenantID).SetVersionID(v.ID).SetKind(AssetImage).
			SetStorageKey(out).SetURL(s.uploads.URL(out)).SetBytes(int64(len(pic))).
			SetWidth(w).SetHeight(h).SetSha256(hex.EncodeToString(sum[:])).
			SetExpiresAt(s.nowFn().Add(DraftTTL)).Exec(ctx)
	})
	if err != nil {
		_ = s.uploads.Delete(ctx, out)
		return nil, err
	}
	s.deleteOriginal(ctx, key)
	s.readUploadLater(ctx, v.TenantID, v.ID)
	return s.db.CreativeVersion.Get(ctx, v.ID)
}

// deleteOriginal deletes an uploaded original, trying a few times; the bucket's lifecycle rule
// removes one that still stays.
func (s *Service) deleteOriginal(ctx context.Context, key string) {
	if err := deleteWithRetry(ctx, s.uploads, key); err != nil {
		s.logger.Warn("uploaded original not deleted", zap.String("key", key), zap.Error(err))
	}
}

// deleteRetries bounds the tries of a file delete; deleteRetryWait is the first wait (doubling).
const (
	deleteRetries   = 3
	deleteRetryWait = 200 * time.Millisecond
)

// deleteWithRetry deletes key, trying up to deleteRetries times with a short doubling wait. A
// missing file is not an error (the store answers nil).
func deleteWithRetry(ctx context.Context, files FileDeleter, key string) error {
	if files == nil || key == "" {
		return nil
	}
	wait := deleteRetryWait
	var err error
	for i := 0; i < deleteRetries; i++ {
		if err = files.Delete(ctx, key); err == nil {
			return nil
		}
		if i == deleteRetries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
	return err
}

// posterJPEG turns the prepared picture (WebP, or PNG) into a JPEG on white, the one picture type
// every platform takes, and returns its size.
func posterJPEG(data []byte) ([]byte, int, int, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	b := img.Bounds()
	// A transparent poster is laid on white, as a feed shows it.
	flat := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for i := range flat.Pix {
		flat.Pix[i] = 0xff
	}
	draw.Draw(flat, flat.Bounds(), img, b.Min, draw.Over)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, flat, &jpeg.Options{Quality: posterJPEGQuality}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), b.Dx(), b.Dy(), nil
}
