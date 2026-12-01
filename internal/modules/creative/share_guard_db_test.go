package creative

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/creativeshare"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// A posted video another business holds a live share of keeps its file; once the share ends the
// after-use countdown starts as usual.
func TestAfterUseKeepsASharedVideo(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	target := uuid.New()
	t.Cleanup(func() {
		_, _ = db.CreativeShare.Delete().Where(creativeshare.SourceTenantID(tid)).Exec(ctx)
		_, _ = db.PublishJob.Delete().Where(publishjob.TenantID(tid)).Exec(ctx)
	})
	b := newBrief(t, s, tid)
	v, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "a"})
	db.CreativeVersion.UpdateOneID(v.ID).SetStatus(StatusApproved).ExecX(ctx)
	a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").
		SetStorageKey("k/shared.mp4").SetURL("https://media.example.com/shared.mp4").SaveX(ctx)
	db.PublishJob.Create().SetTenantID(tid).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).
		SetPlatform("youtube").SetScheduledAt(time.Now()).SetStatus("published").SetDedupeKey(uuid.NewString()).SaveX(ctx)
	sh := db.CreativeShare.Create().SetSourceTenantID(tid).SetTargetTenantID(target).SetVersionID(v.ID).SetAssetID(a.ID).
		SetDirection("offer").SetStatus("active").SetExpiresAt(time.Now().Add(time.Hour)).SaveX(ctx)

	u := &AfterUse{DB: db}
	if err := u.Check(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := db.CreativeAsset.GetX(ctx, a.ID); got.ExpiresAt != nil {
		t.Fatal("a shared video must keep its file")
	}
	db.CreativeShare.UpdateOneID(sh.ID).SetStatus("revoked").ExecX(ctx)
	if err := u.Check(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := db.CreativeAsset.GetX(ctx, a.ID); got.ExpiresAt == nil {
		t.Fatal("after the share the countdown starts")
	}
}
