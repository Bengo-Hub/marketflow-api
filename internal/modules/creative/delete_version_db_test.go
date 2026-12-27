package creative

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
)

type fakeFiles struct {
	deleted []string
	fail    bool
}

func (f *fakeFiles) Delete(_ context.Context, key string) error {
	if f.fail {
		return errors.New("storage down")
	}
	f.deleted = append(f.deleted, key)
	return nil
}

// An admin deletes one draft version and it is gone at once with its files; the ad's last
// version, an approved one, or one whose files cannot be deleted stays.
func TestDeleteVersionNow(t *testing.T) {
	db := openDB(t)
	files := &fakeFiles{}
	s := NewService(db, zap.NewNop()).WithFiles(files)
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	first, err := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "a"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "b"})
	if err != nil {
		t.Fatal(err)
	}
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(first.ID).SetKind("image").
		SetStorageKey("k/first.jpg").SetURL("https://media.example.com/first.jpg").SaveX(ctx)

	files.fail = true
	if err := s.DeleteVersion(ctx, tid, first.ID); !errors.Is(err, ErrFilesUnavailable) {
		t.Fatalf("a storage failure must keep everything, got %v", err)
	}
	if _, err := db.CreativeVersion.Get(ctx, first.ID); err != nil {
		t.Fatal("the version went although its file stayed")
	}
	files.fail = false
	if err := s.DeleteVersion(ctx, tid, first.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := db.CreativeVersion.Get(ctx, first.ID); err == nil {
		t.Fatal("the version is still there")
	}
	if n := db.CreativeAsset.Query().Where(creativeasset.VersionID(first.ID)).CountX(ctx); n != 0 || len(files.deleted) != 1 {
		t.Fatalf("assets left %d, files deleted %v", n, files.deleted)
	}
	if err := s.DeleteVersion(ctx, tid, second.ID); !errors.Is(err, ErrLastVersion) {
		t.Fatalf("the last version must stay, got %v", err)
	}
	third, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "c"})
	db.CreativeVersion.UpdateOneID(third.ID).SetApprovedAt(time.Now()).ExecX(ctx)
	if err := s.DeleteVersion(ctx, tid, third.ID); !errors.Is(err, ErrVersionApproved) {
		t.Fatalf("an approved version must stay, got %v", err)
	}
}

// An admin deletes an archived ad for good (J5): every version, approved ones included, and every
// file go at once, but not while a running campaign still uses it, and never a live ad.
func TestDeleteArchivedBriefNow(t *testing.T) {
	db := openDB(t)
	files := &fakeFiles{}
	s := NewService(db, zap.NewNop()).WithFiles(files)
	tid := newTenant(t, db)
	ctx := context.Background()
	db.Tenant.Create().SetID(tid).SetName("Delete Co").SetSlug("delete-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(context.Background()) })
	b := newBrief(t, s, tid)
	draft, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "a"})
	kept, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "b"})
	db.CreativeVersion.UpdateOneID(kept.ID).SetApprovedAt(time.Now()).SetStatus(StatusApproved).ExecX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(draft.ID).SetKind("image").
		SetStorageKey("k/draft.jpg").SetURL("https://media.example.com/draft.jpg").SaveX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(kept.ID).SetKind("video").
		SetStorageKey("k/kept.mp4").SetURL("https://media.example.com/kept.mp4").SaveX(ctx)

	if err := s.DeleteBrief(ctx, tid, b.ID); !errors.Is(err, ErrNotDeletable) {
		t.Fatalf("a live ad must stay, got %v", err)
	}
	db.CreativeBrief.UpdateOneID(b.ID).SetStatus("archived").ExecX(ctx)
	c := db.Campaign.Create().SetTenantID(tid).SetName("boost").SetCampaignType("boost").SetPlatform("meta").SetStatus("active").
		SetCreativeVersionID(kept.ID).SaveX(ctx)
	if err := s.DeleteBrief(ctx, tid, b.ID); !errors.Is(err, ErrBriefInUse) {
		t.Fatalf("a running boost keeps the ad, got %v", err)
	}
	db.Campaign.UpdateOneID(c.ID).SetStatus("completed").ExecX(ctx)
	files.fail = true
	if err := s.DeleteBrief(ctx, tid, b.ID); !errors.Is(err, ErrFilesUnavailable) {
		t.Fatalf("a storage failure must keep the rows, got %v", err)
	}
	files.fail = false
	if err := s.DeleteBrief(ctx, tid, b.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := db.CreativeBrief.Get(ctx, b.ID); err == nil {
		t.Fatal("the ad is still there")
	}
	if n := db.CreativeAsset.Query().Where(creativeasset.TenantID(tid)).CountX(ctx); n != 0 || len(files.deleted) != 2 {
		t.Fatalf("assets left %d, files deleted %v", n, files.deleted)
	}
}

// An approved poster is deleted for good like a video (owner, 2026-12-07): every file and row goes,
// but not while a live ad or a scheduled post uses it; the ad's last poster takes the ad with it.
func TestDeletePosterForever(t *testing.T) {
	db := openDB(t)
	files := &fakeFiles{}
	s := NewService(db, zap.NewNop()).WithFiles(files)
	tid := newTenant(t, db)
	ctx := context.Background()
	db.Tenant.Create().SetID(tid).SetName("Poster Co").SetSlug("poster-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(context.Background()) })
	b := newBrief(t, s, tid)
	poster, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "a"})
	other, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "b"})
	db.CreativeVersion.UpdateOneID(poster.ID).SetApprovedAt(time.Now()).SetStatus(StatusApproved).ExecX(ctx)
	img := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(poster.ID).SetKind("image").
		SetStorageKey("k/poster.jpg").SetURL("https://media.example.com/poster.jpg").SaveX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(poster.ID).SetKind("image").
		SetStorageKey("k/poster-9x16.jpg").SetURL("https://media.example.com/poster-9x16.jpg").SaveX(ctx)

	// A live ad keeps it.
	c := db.Campaign.Create().SetTenantID(tid).SetName("boost").SetCampaignType("boost").SetPlatform("meta").SetStatus("active").
		SetCreativeVersionID(poster.ID).SaveX(ctx)
	if _, err := s.DeleteForever(ctx, tid, poster.ID); !errors.Is(err, ErrVersionInUse) {
		t.Fatalf("a live ad keeps the poster, got %v", err)
	}
	db.Campaign.UpdateOneID(c.ID).SetStatus("completed").ExecX(ctx)
	// A scheduled post keeps it too.
	job := db.PublishJob.Create().SetTenantID(tid).SetAssetID(img.ID).SetConnectedAccountID(tid).SetPlatform("facebook").
		SetScheduledAt(time.Now().Add(24 * time.Hour)).SetDedupeKey(img.ID.String() + ":fb").SaveX(ctx)
	if _, err := s.DeleteForever(ctx, tid, poster.ID); !errors.Is(err, ErrVersionInUse) {
		t.Fatalf("a scheduled post keeps the poster, got %v", err)
	}
	if len(files.deleted) != 0 {
		t.Fatalf("files deleted while in use: %v", files.deleted)
	}
	db.PublishJob.UpdateOneID(job.ID).SetStatus("published").ExecX(ctx)

	gone, err := s.DeleteForever(ctx, tid, poster.ID)
	if err != nil || gone {
		t.Fatalf("delete: brief gone %v, %v", gone, err)
	}
	if _, err := db.CreativeVersion.Get(ctx, poster.ID); err == nil {
		t.Fatal("the poster is still there")
	}
	if n := db.CreativeAsset.Query().Where(creativeasset.VersionID(poster.ID)).CountX(ctx); n != 0 || len(files.deleted) != 2 {
		t.Fatalf("assets left %d, files deleted %v", n, files.deleted)
	}
	// The last poster takes the ad with it.
	if gone, err := s.DeleteForever(ctx, tid, other.ID); err != nil || !gone {
		t.Fatalf("last version: brief gone %v, %v", gone, err)
	}
	if _, err := db.CreativeBrief.Get(ctx, b.ID); err == nil {
		t.Fatal("the ad is still there")
	}
}

// A posted ad is deleted whole (owner, 2026-12-28): a failed version left beside it does not keep
// the ad in the Studio, and the calendar keeps the post with its link to the platform.
func TestDeletePostedAdLeavesOnlyTheCalendar(t *testing.T) {
	db := openDB(t)
	files := &fakeFiles{}
	s := NewService(db, zap.NewNop()).WithFiles(files)
	tid := newTenant(t, db)
	ctx := context.Background()
	db.Tenant.Create().SetID(tid).SetName("Posted Co").SetSlug("posted-" + tid.String()).ExecX(ctx)
	b := newBrief(t, s, tid)
	poster, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "a"})
	failed, _ := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "b"})
	db.CreativeVersion.UpdateOneID(poster.ID).SetApprovedAt(time.Now()).SetStatus(StatusApproved).ExecX(ctx)
	db.CreativeVersion.UpdateOneID(failed.ID).SetStatus(StatusFailed).SetError("it took too long").ExecX(ctx)
	img := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(poster.ID).SetKind("image").
		SetStorageKey("k/posted.jpg").SetURL("https://media.example.com/posted.jpg").SaveX(ctx)
	job := db.PublishJob.Create().SetTenantID(tid).SetAssetID(img.ID).SetConnectedAccountID(tid).SetPlatform("instagram").
		SetScheduledAt(time.Now()).SetStatus("published").SetPermalink("https://www.instagram.com/p/abc/").
		SetDedupeKey(img.ID.String() + ":ig").SaveX(ctx)

	gone, err := s.DeleteForever(ctx, tid, poster.ID)
	if err != nil || !gone {
		t.Fatalf("the ad goes with its posted poster: gone %v, %v", gone, err)
	}
	if _, err := db.CreativeBrief.Get(ctx, b.ID); err == nil {
		t.Fatal("the ad is still in the Studio")
	}
	kept, err := db.PublishJob.Get(ctx, job.ID)
	if err != nil || kept.Permalink != "https://www.instagram.com/p/abc/" || kept.Status != "published" {
		t.Fatalf("the calendar keeps the post and its link: %+v, %v", kept, err)
	}
}
