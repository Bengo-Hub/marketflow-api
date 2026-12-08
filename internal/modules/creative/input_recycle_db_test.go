package creative

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// fakePictures is Brand images in the tenant's metadata, without object storage.
type fakePictures struct {
	db      *ent.Client
	deleted []string
}

func (f *fakePictures) MarkUsed(ctx context.Context, tid uuid.UUID, keys []string) (int, error) {
	return f.update(ctx, tid, func(img *brandimages.Image) bool {
		for _, k := range keys {
			if img.Key == k && brandimages.DeviceUpload(*img) {
				img.UsedAt = time.Now().UTC().Format(time.RFC3339)
				return true
			}
		}
		return false
	})
}

func (f *fakePictures) Delete(ctx context.Context, tid uuid.UUID, id string) error {
	t := f.db.Tenant.GetX(ctx, tid)
	var keep []brandimages.Image
	for _, img := range brandimages.Read(t.Metadata) {
		if img.ID != id {
			keep = append(keep, img)
		}
	}
	meta := copyMap(t.Metadata)
	meta[brandimages.MetadataKey] = keep
	f.deleted = append(f.deleted, id)
	return f.db.Tenant.UpdateOneID(tid).SetMetadata(meta).Exec(ctx)
}

func (f *fakePictures) SetKeep(ctx context.Context, tid uuid.UUID, id string, keep bool) (brandimages.View, error) {
	_, err := f.update(ctx, tid, func(img *brandimages.Image) bool {
		if img.ID == id {
			img.Keep = keep
			return true
		}
		return false
	})
	return brandimages.View{ID: id}, err
}

func (f *fakePictures) update(ctx context.Context, tid uuid.UUID, change func(*brandimages.Image) bool) (int, error) {
	t := f.db.Tenant.GetX(ctx, tid)
	imgs := brandimages.Read(t.Metadata)
	n := 0
	for i := range imgs {
		if change(&imgs[i]) {
			n++
		}
	}
	meta := copyMap(t.Metadata)
	meta[brandimages.MetadataKey] = imgs
	return n, f.db.Tenant.UpdateOneID(tid).SetMetadata(meta).Exec(ctx)
}

type recycleFiles struct{ deleted []string }

func (f *recycleFiles) Delete(_ context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return nil
}

// Over the recycle level, used uploads go oldest use first until the uploads are back under it;
// kept ones, logos, unused ones and inputs a waiting version needs stay. Below the level, and on
// an unlimited plan, nothing goes.
func TestRecycleDeletesUsedUploadsOverTheLevel(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := newTenant(t, db)
	prefix := brandimages.Prefix(tid)
	mb := 1 << 20
	day := func(d int) string {
		return time.Now().UTC().Add(-time.Duration(d) * 24 * time.Hour).Format(time.RFC3339)
	}
	imgs := []brandimages.Image{
		{ID: "old", Key: prefix + "old.webp", Bytes: 100 * mb, UsedAt: day(9)},
		{ID: "newer", Key: prefix + "newer.webp", Bytes: 100 * mb, UsedAt: day(3)},
		{ID: "newest", Key: prefix + "newest.webp", Bytes: 100 * mb, UsedAt: day(1)},
		{ID: "kept", Key: prefix + "kept.webp", Bytes: 100 * mb, UsedAt: day(20), Keep: true},
		{ID: "unused", Key: prefix + "unused.webp", Bytes: 100 * mb},
		{ID: "logo", Key: prefix + "logo.png", Bytes: 10 * mb, UsedAt: day(30), Logo: true},
		{ID: "site", Key: prefix + "site.webp", Bytes: 10 * mb, UsedAt: day(30), Source: "https://example.com/a.jpg"},
		{ID: "waiting", Key: prefix + "waiting.webp", Bytes: 50 * mb, UsedAt: day(15)},
	}
	db.Tenant.Create().SetID(tid).SetName("Recycle Co").SetSlug("recycle-" + tid.String()).
		SetMetadata(map[string]any{brandimages.MetadataKey: imgs}).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(context.Background()) })

	// A version still rendering needs "waiting".
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("ad").SaveX(ctx)
	db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindVideoAd).SetTier("standard").
		SetFormat("1080x1920").SetStatus(StatusRendering).SetCopy(map[string]any{}).
		SetMetadata(map[string]any{metaBrandImageKeys: []any{prefix + "waiting.webp"}}).ExecX(ctx)

	limit := 1000 // MB: the level is 500 MB; the uploads take 550 MB
	guard := &library.Guard{DB: db, Ents: func(context.Context, string) *subscriptions.Entitlements {
		return &subscriptions.Entitlements{Limits: map[string]int{library.LimitMB: limit}}
	}}
	pics, files := &fakePictures{db: db}, &recycleFiles{}
	r := NewInputRecycler(db, guard, pics, files, zap.NewNop())

	if n := r.Recycle(ctx, tid); n != 1 || len(pics.deleted) != 1 || pics.deleted[0] != "old" {
		t.Fatalf("recycled %d: %v (want only the oldest used, \"old\")", n, pics.deleted)
	}
	space, err := r.Space(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if !space.Recycles || space.RecycleAtMB != 500 || space.UsedMB != 450 || !strings.Contains(space.Rule, "500 MB") {
		t.Fatalf("space %+v", space)
	}
	for _, it := range space.Items {
		if it.ID == "waiting" && !it.InUse {
			t.Fatal("the rendering version's input is not marked in use")
		}
		if it.ID == "logo" || it.ID == "site" {
			t.Fatalf("%s listed as a device upload", it.ID)
		}
	}

	// Under the level nothing more goes.
	if n := r.Recycle(ctx, tid); n != 0 {
		t.Fatalf("recycled %d under the level", n)
	}
	// A smaller plan: everything used, unkept and unneeded goes, oldest first; kept, unused and
	// waiting stay.
	limit = 200
	r.Recycle(ctx, tid)
	if strings.Join(pics.deleted, ",") != "old,newer,newest" {
		t.Fatalf("deleted %v", pics.deleted)
	}
	// An unlimited plan never recycles.
	limit = -1
	pics.deleted = nil
	if n := r.Recycle(ctx, tid); n != 0 {
		t.Fatalf("unlimited plan recycled %d", n)
	}
}

// A finished ad marks the clips and pictures it used, and the clip is then recycled with its
// file and asset row; a kept clip stays.
func TestMarkUsedAndRecycleClips(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := newTenant(t, db)
	db.Tenant.Create().SetID(tid).SetName("Clip Co").SetSlug("clip-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(context.Background()) })
	clip := func(name string, keep bool) (uuid.UUID, string) {
		b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle(name).SaveX(ctx)
		meta := map[string]any{"source": SourceUpload, "use": "scene"}
		if keep {
			meta[metaInputKeep] = true
		}
		v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindVideo).SetTier("standard").
			SetFormat("1080x1920").SetStatus(StatusReady).SetCopy(map[string]any{}).SetMetadata(meta).SaveX(ctx)
		url := "https://media.example.com/marketflow/" + tid.String() + "/video-drafts/" + name + ".mp4"
		db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind(AssetVideo).SetStorageKey("k/" + name).
			SetURL(url).SetBytes(300 << 20).SetDurationMs(12000).ExecX(ctx)
		return v.ID, url
	}
	_, used := clip("used", false)
	keptID, kept := clip("kept", true)

	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("ad").SaveX(ctx)
	ad := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindVideoAd).SetTier("standard").
		SetFormat("1080x1920").SetStatus(StatusApproved).SetCopy(map[string]any{}).
		SetMetadata(map[string]any{"footage_urls": []any{used + "?sig=1", kept}}).SaveX(ctx)

	guard := &library.Guard{DB: db, Ents: func(context.Context, string) *subscriptions.Entitlements {
		return &subscriptions.Entitlements{Limits: map[string]int{library.LimitMB: 500}}
	}}
	files := &recycleFiles{}
	r := NewInputRecycler(db, guard, &fakePictures{db: db}, files, zap.NewNop())
	r.MarkUsed(ctx, ad)
	if len(files.deleted) != 1 || files.deleted[0] != "k/used" {
		t.Fatalf("deleted files %v", files.deleted)
	}
	space, _ := r.Space(ctx, tid)
	if len(space.Items) != 1 || space.Items[0].ID != keptID.String() || space.Items[0].UsedAt == nil || !space.Items[0].Keep {
		t.Fatalf("items %+v", space.Items)
	}
	// Keep can be taken off, and another tenant cannot touch it.
	if err := r.SetKeep(ctx, uuid.New(), InputClip, keptID.String(), false); err == nil {
		t.Fatal("another tenant changed the clip")
	}
	if err := r.SetKeep(ctx, tid, InputClip, keptID.String(), false); err != nil {
		t.Fatal(err)
	}
}

// The recycle rule and clip limits read their svcconfig objects within bounds.
func TestRecycleAndClipRules(t *testing.T) {
	if r := recycleRulesFrom(nil); r.Pct != 50 || r.RetryDays != 7 || r.Off {
		t.Fatalf("defaults %+v", r)
	}
	if r := recycleRulesFrom(map[string]any{"threshold_pct": 70.0, "off": true, "retry_days": 500.0}); r.Pct != 70 || !r.Off || r.RetryDays != 7 {
		t.Fatalf("rules %+v", r)
	}
	if c := clipRulesFrom(map[string]any{"max_seconds": 45.0, "max_mb": 1.0}); c.MaxSeconds != 45 || c.MaxMB != 200 {
		t.Fatalf("clip rules %+v", c)
	}
	if !isClipUse("scene") || !isClipUse("remix") || isClipUse("post") {
		t.Fatal("clip uses")
	}
}

// A clip over the limits, or of another type, is refused before anything is stored.
func TestCheckClipRefusesLongOrOddClips(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	// The tenant's own limits, so the platform row in a shared database does not decide the test.
	if err := svcconfig.SetTenant(ctx, db, tid, ClipUploadsKey, `{"max_seconds": 30, "max_mb": 200}`, "test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(context.Background())
	})
	for name, in := range map[string]UploadInput{
		"too long": {Filename: "a.mp4", ContentType: "video/mp4", Size: 1 << 20, DurationMs: 45000},
		"too big":  {Filename: "a.mp4", ContentType: "video/mp4", Size: 300 << 20, DurationMs: 10000},
		"no time":  {Filename: "a.mp4", ContentType: "video/mp4", Size: 1 << 20},
		"type":     {Filename: "a.avi", ContentType: "video/x-msvideo", Size: 1 << 20, DurationMs: 10000},
	} {
		if _, err := s.checkClip(ctx, tid, &in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := UploadInput{Filename: "IMG_1.MOV", ContentType: "video/quicktime", Size: 40 << 20, DurationMs: 29000}
	if _, err := s.checkClip(ctx, tid, &ok); err != nil {
		t.Fatalf("phone clip refused: %v", err)
	}
}
