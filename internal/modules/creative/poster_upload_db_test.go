package creative

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// remoteStore signs links without calling anything (no bucket creation).
func remoteStore(t *testing.T) *objectstore.Store {
	t.Helper()
	store, err := objectstore.New("marketflow", objectstore.Config{Endpoint: "https://r2.example.com", AccessKeyID: "test-access-key",
		SecretAccessKey: "test-secret-not-real", PublicBucket: "pub", PrivateBucket: "priv", Region: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func localStore(t *testing.T) *objectstore.Store {
	t.Helper()
	store, err := objectstore.New("marketflow", objectstore.Config{LocalRoot: t.TempDir(), LocalURLBase: "http://localhost/media"})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func pngPicture(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A picture upload is a poster version for posting: one signed PUT to the private poster-sources
// type, the images size limit, and posting only.
func TestStartUploadTakesAPosterPicture(t *testing.T) {
	db := openDB(t)
	tid := newTenant(t, db)
	s := NewService(db, zap.NewNop()).WithUploads(remoteStore(t))
	ctx := context.Background()

	tk, err := s.StartUpload(ctx, tid, nil, UploadInput{Title: "Sale poster", Filename: "sale.png", ContentType: "image/png",
		Size: 400 << 10, Width: 1080, Height: 1350, Use: "post"})
	if err != nil {
		t.Fatal(err)
	}
	if tk.URL == "" || tk.UploadID != "" || tk.Headers["Content-Type"] != "image/png" {
		t.Fatalf("ticket %+v", tk)
	}
	v := db.CreativeVersion.GetX(ctx, uuid.MustParse(tk.VersionID))
	if v.Kind != KindPoster || v.Status != StatusUploading || v.Format != "1080x1350" || v.Metadata["source"] != SourceUpload {
		t.Fatalf("version %+v", v)
	}
	if key, _ := v.Metadata["source_key"].(string); !bytes.Contains([]byte(key), []byte("/"+TypePosterSources+"/")) {
		t.Fatalf("source key %q", key)
	}

	for name, in := range map[string]UploadInput{
		"too big":  {Title: "x", Filename: "x.png", ContentType: "image/png", Size: PosterUploadMaxBytes() + 1},
		"a scene":  {Title: "x", Filename: "x.png", ContentType: "image/png", Size: 10, Use: "scene"},
		"a gif":    {Title: "x", Filename: "x.gif", ContentType: "image/gif", Size: 10},
		"no bytes": {Title: "x", Filename: "x.jpg", ContentType: "image/jpeg"},
	} {
		if _, err := s.StartUpload(ctx, tid, nil, in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Completing a poster upload prepares the picture (a JPEG within the social size), stores it as
// the version's poster, deletes the original and readies the version; a file that is not a
// picture fails the version with a plain reason and leaves nothing behind.
func TestCompletePosterUploadPreparesAndDeletesTheOriginal(t *testing.T) {
	db := openDB(t)
	tid := newTenant(t, db)
	store := localStore(t)
	s := NewService(db, zap.NewNop()).WithUploads(store)
	ctx := context.Background()

	upload := func(data []byte) *ent.CreativeVersion {
		key, err := store.NewKey(objectstore.Owner{TenantID: tid.String()}, TypePosterSources, ".png")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Put(ctx, key, data, "image/png"); err != nil {
			t.Fatal(err)
		}
		b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Poster").SetMetadata(map[string]any{"source": SourceUpload}).SaveX(ctx)
		return db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindPoster).
			SetTier("standard").SetFormat("1080x1920").SetStatus(StatusUploading).SetCopy(map[string]any{}).
			SetMetadata(map[string]any{"source": SourceUpload, "source_key": key, "use": "post"}).SaveX(ctx)
	}

	v := upload(pngPicture(t, 1600, 1600))
	got, err := s.CompleteUpload(ctx, tid, v.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusReady || got.Format != "1080x1080" {
		t.Fatalf("version %s %s", got.Status, got.Format)
	}
	a := db.CreativeAsset.Query().Where(creativeasset.VersionID(v.ID)).OnlyX(ctx)
	if a.Kind != AssetImage || a.Width != posterSideMax || a.Height != posterSideMax || a.ExpiresAt == nil {
		t.Fatalf("asset %+v", a)
	}
	data, _, err := store.Get(ctx, a.StorageKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("stored poster is not a JPEG: %v", err)
	}
	if ok, _ := store.Exists(ctx, v.Metadata["source_key"].(string)); ok {
		t.Fatal("the original must be deleted")
	}
	if _, err := s.CompleteUpload(ctx, tid, v.ID, nil); !ent.IsNotFound(err) {
		t.Fatalf("a second complete: %v", err)
	}

	bad := upload([]byte("this is not a picture at all"))
	if _, err := s.CompleteUpload(ctx, tid, bad.ID, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad file: %v", err)
	}
	if got := db.CreativeVersion.GetX(ctx, bad.ID); got.Status != StatusFailed || got.Error == "" {
		t.Fatalf("bad version %s %q", got.Status, got.Error)
	}
	if ok, _ := store.Exists(ctx, bad.Metadata["source_key"].(string)); ok {
		t.Fatal("a refused original must be deleted")
	}
}

type countingFiles struct {
	deleted []string
	fail    int // the first fail deletes fail
}

func (f *countingFiles) Delete(_ context.Context, key string) error {
	if f.fail > 0 {
		f.fail--
		return errors.New("store down")
	}
	f.deleted = append(f.deleted, key)
	return nil
}

// An approved upload's files are deleted once every post is published (a failed or waiting post
// keeps them), retried a few times, and the version is marked; a made ad is left to its countdown.
func TestUploadIsDeletedOncePosted(t *testing.T) {
	db := openDB(t)
	tid := newTenant(t, db)
	ctx := context.Background()
	t.Cleanup(func() { _, _ = db.PublishJob.Delete().Where(publishjob.TenantID(tid)).Exec(ctx) })

	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Upload").SaveX(ctx)
	no := 0
	version := func(upload bool) *ent.CreativeVersion {
		md := map[string]any{}
		if upload {
			md["source"] = SourceUpload
		}
		no++
		return db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(no).SetKind(KindVideo).
			SetTier("standard").SetFormat("1080x1920").SetStatus(StatusApproved).SetCopy(map[string]any{}).SetMetadata(md).SaveX(ctx)
	}
	asset := func(v *ent.CreativeVersion, kind, key string) *ent.CreativeAsset {
		return db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind(kind).SetStorageKey(key).
			SetURL("https://media.example.com/" + key).SaveX(ctx)
	}
	job := func(a *ent.CreativeAsset, platform, status string) *ent.PublishJob {
		return db.PublishJob.Create().SetTenantID(tid).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).
			SetPlatform(platform).SetScheduledAt(time.Now()).SetStatus(status).SetDedupeKey(uuid.NewString()).SaveX(ctx)
	}

	files := &countingFiles{fail: 1} // the first try fails, the retry deletes
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	u := &AfterUse{DB: db, Files: files, Now: func() time.Time { return now }}

	up := version(true)
	video := asset(up, AssetVideo, "k/up.mp4")
	asset(up, "rendition", "k/up-916.mp4")
	fb := job(video, "facebook", "published")
	ig := job(video, "instagram", "pending")

	u.CheckJob(ctx, fb.ID.String())
	if len(files.deleted) != 0 {
		t.Fatal("a post still waiting keeps the upload")
	}
	db.PublishJob.UpdateOneID(ig.ID).SetStatus("failed").ExecX(ctx)
	u.CheckJob(ctx, ig.ID.String())
	if len(files.deleted) != 0 {
		t.Fatal("a failed post may be retried: the upload stays")
	}
	db.PublishJob.UpdateOneID(ig.ID).SetStatus("published").ExecX(ctx)
	u.CheckJob(ctx, ig.ID.String())
	if len(files.deleted) != 2 {
		t.Fatalf("deleted %v", files.deleted)
	}
	if n := db.CreativeAsset.Query().Where(creativeasset.VersionID(up.ID), creativeasset.PurgedAtIsNil()).CountX(ctx); n != 0 {
		t.Fatalf("%d files still live", n)
	}
	if got := db.CreativeVersion.GetX(ctx, up.ID); got.Metadata[MetaMediaDeletedAt] != now.Format(time.RFC3339) || got.Metadata["source"] != SourceUpload {
		t.Fatalf("metadata %v", got.Metadata)
	}

	// The store refusing every try: the file is set to expire now for the hourly purge.
	down := &countingFiles{fail: 100}
	u.Files = down
	up2 := version(true)
	pic := asset(up2, AssetImage, "k/poster.jpg")
	j := job(pic, "facebook", "published")
	u.CheckJob(ctx, j.ID.String())
	if got := db.CreativeAsset.GetX(ctx, pic.ID); got.PurgedAt != nil || got.ExpiresAt == nil || !got.ExpiresAt.Equal(now) {
		t.Fatalf("refused delete: %+v", got)
	}

	// A made ad keeps the usual countdown.
	made := version(false)
	mv := asset(made, AssetVideo, "k/made.mp4")
	mj := job(mv, "facebook", "published")
	u.Files = files
	u.CheckJob(ctx, mj.ID.String())
	if got := db.CreativeAsset.GetX(ctx, mv.ID); got.PurgedAt != nil || got.ExpiresAt == nil || !got.ExpiresAt.Equal(now.Add(AfterUseTTL)) {
		t.Fatalf("made ad: %+v", got)
	}
}

func TestUploadPostsDone(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want bool
	}{
		{nil, false}, {[]string{"published"}, true}, {[]string{"published", "cancelled"}, true},
		{[]string{"cancelled"}, false}, {[]string{"published", "failed"}, false}, {[]string{"published", "processing"}, false},
	} {
		if got := uploadPostsDone(c.in); got != c.want {
			t.Errorf("%v = %v", c.in, got)
		}
	}
}
