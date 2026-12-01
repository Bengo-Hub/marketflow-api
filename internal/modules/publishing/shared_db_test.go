package publishing

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeshare"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/modules/videoshare"
)

// A business posts a video another business shares with it: the post reads the source's file
// through the share, a stranger cannot reach it, and once the share is revoked a post that has
// not started is stopped.
func TestSharedVideoPostsThroughTheShare(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	src, dst, stranger := uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		for _, id := range []uuid.UUID{src, dst, stranger} {
			_, _ = db.CreativeShare.Delete().Where(creativeshare.Or(creativeshare.SourceTenantID(id), creativeshare.TargetTenantID(id))).Exec(ctx)
			_, _ = db.PublishJob.Delete().Where(publishjob.TenantID(id)).Exec(ctx)
			_, _ = db.CreativeAsset.Delete().Where(creativeasset.TenantID(id)).Exec(ctx)
			_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantID(id)).Exec(ctx)
			_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantID(id)).Exec(ctx)
		}
	})
	b := db.CreativeBrief.Create().SetTenantID(src).SetTitle("Launch").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(src).SetBriefID(b.ID).SetVersionNo(1).SetKind("video_ad").
		SetFormat("1080x1920").SetStatus("approved").SaveX(ctx)
	a := db.CreativeAsset.Create().SetTenantID(src).SetVersionID(v.ID).SetKind("video").SetStorageKey("k/v.mp4").
		SetURL("https://media.example.com/v.mp4").SetBytes(2048).SetDurationMs(15000).SetWidth(1080).SetHeight(1920).SaveX(ctx)

	// No share yet: the target cannot reach the source's file.
	if _, _, err := assetOwner(ctx, db, dst, a.ID); !ent.IsNotFound(err) {
		t.Fatalf("before sharing: %v", err)
	}
	sh := db.CreativeShare.Create().SetSourceTenantID(src).SetTargetTenantID(dst).SetVersionID(v.ID).SetAssetID(a.ID).
		SetDirection(videoshare.DirOffer).SetStatus(videoshare.StatusActive).SetExpiresAt(time.Now().Add(24 * time.Hour)).SaveX(ctx)

	owner, share, err := assetOwner(ctx, db, dst, a.ID)
	if err != nil || owner != src || share == nil || share.ID != sh.ID {
		t.Fatalf("shared owner %v %v %v", owner, share, err)
	}
	if owner, share, err := assetOwner(ctx, db, src, a.ID); err != nil || owner != src || share != nil {
		t.Fatalf("own file %v %v %v", owner, share, err)
	}
	if _, _, err := assetOwner(ctx, db, stranger, a.ID); !ent.IsNotFound(err) {
		t.Fatalf("stranger: %v", err)
	}
	if owner, _, err := versionOwner(ctx, db, dst, v.ID); err != nil || owner != src {
		t.Fatalf("version owner %v %v", owner, err)
	}

	// The target's job reads the source's file.
	store := &EntStore{DB: db}
	row := db.PublishJob.Create().SetTenantID(dst).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).SetPlatform(YouTube).
		SetScheduledAt(time.Now()).SetDedupeKey(uuid.NewString()).
		SetMetadata(map[string]any{metaShareID: sh.ID.String(), metaSourceTenant: src.String()}).SaveX(ctx)
	j, err := store.load(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if j.TenantID != dst.String() || j.assetTenant() != src.String() || j.Video.URL != a.URL {
		t.Fatalf("job %+v", j)
	}
	// Revoked: a post that has not started is not made.
	db.CreativeShare.UpdateOneID(sh.ID).SetStatus(videoshare.StatusRevoked).ExecX(ctx)
	if _, err := store.load(ctx, row); err == nil {
		t.Fatal("a revoked share must stop a waiting post")
	}
	// A job without share metadata never reads another business's file.
	plain := db.PublishJob.Create().SetTenantID(dst).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).SetPlatform(YouTube).
		SetScheduledAt(time.Now()).SetDedupeKey(uuid.NewString()).SaveX(ctx)
	if _, err := store.load(ctx, plain); err == nil {
		t.Fatal("a job without the share must not read the source's file")
	}
}
