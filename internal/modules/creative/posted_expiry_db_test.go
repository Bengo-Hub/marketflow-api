package creative

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// The hourly sweep starts the after-use countdown on a video whose posts are done; a video a live
// boost still uses, or one with a post still waiting, keeps its file (owner 2026-11-30).
func TestSweepPostedKeepsFilesStillNeeded(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	now := time.Now()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Sweep Co").SetSlug("sweep-" + tid.String()).ExecX(ctx)
	u := &AfterUse{DB: db, Logger: zap.NewNop(), Now: func() time.Time { return now }}
	p := (&Purger{db: db, logger: zap.NewNop(), nowFn: func() time.Time { return now }}).WithAfterUse(u)
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Aloe gel").SaveX(ctx)
	video := func(n int) (uuid.UUID, uuid.UUID) {
		v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(n).SetKind("video_ad").SetFormat("9:16").
			SetStatus(StatusApproved).SaveX(ctx)
		a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").
			SetStorageKey("k/" + uuid.NewString() + ".mp4").SetURL("https://media.example.com/v.mp4").SaveX(ctx)
		return v.ID, a.ID
	}
	job := func(asset uuid.UUID, status string) {
		db.PublishJob.Create().SetTenantID(tid).SetAssetID(asset).SetConnectedAccountID(uuid.New()).SetPlatform("youtube").
			SetKind("organic").SetScheduledAt(now).SetStatus(status).SetDedupeKey(asset.String() + ":" + uuid.NewString()).SaveX(ctx)
	}
	_, done := video(1)
	_, waiting := video(2)
	boostedVer, boosted := video(3)
	job(done, "published")
	job(waiting, "published")
	job(waiting, "pending")
	job(boosted, "published")
	db.Campaign.Create().SetTenantID(tid).SetName("boost").SetCampaignType("boost").SetPlatform("meta").SetStatus("active").
		SetCreativeVersionID(boostedVer).SaveX(ctx)
	if _, err := p.SweepPosted(ctx); err != nil {
		t.Fatal(err)
	}
	counting := func(id uuid.UUID) bool { return db.CreativeAsset.GetX(ctx, id).ExpiresAt != nil }
	if !counting(done) || counting(waiting) || counting(boosted) {
		t.Fatalf("done %v waiting %v boosted %v", counting(done), counting(waiting), counting(boosted))
	}
	if got := db.CreativeAsset.GetX(ctx, done).ExpiresAt; got.Sub(now.Add(AfterUseTTL)).Abs() > time.Second {
		t.Fatalf("countdown %v", got)
	}
}
