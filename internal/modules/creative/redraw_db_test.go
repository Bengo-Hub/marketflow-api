package creative

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// A redraw queues a new poster with the same words, size, pictures, tactics and layout, then
// deletes the old one with its files; a failed or approved-but-unposted poster may be redrawn, a
// posted or scheduled one is kept.
func TestRedrawPoster(t *testing.T) {
	db := openDB(t)
	files := &fakeFiles{}
	s := NewService(db, zap.NewNop()).WithFiles(files)
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	t.Cleanup(func() {
		_, _ = db.PublishJob.Delete().Where(publishjob.TenantID(tid)).Exec(context.Background())
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantID(tid)).Exec(context.Background())
	})

	old, err := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "A jar of shea butter", Format: "1080x1920", Tier: "premium",
		Headline: "Soft skin", Subline: "All day", Price: "KES 850", CTA: "Order on WhatsApp",
		PhotoURLs: []string{"https://example.com/jar.jpg"}, Layout: "benefits", Points: []string{"Helps dry skin", "No perfume"}, AccentWord: "Soft"})
	if err != nil {
		t.Fatal(err)
	}
	meta := copyMap(old.Metadata)
	meta[metaTactics] = []any{"social_proof"}
	meta[metaBrandImageKeys] = []any{"brand/" + tid.String() + "/a.jpg"}
	db.CreativeVersion.UpdateOneID(old.ID).SetMetadata(meta).SetStatus(StatusFailed).SetError("route down").ExecX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(old.ID).SetKind("image").
		SetStorageKey("k/old.jpg").SetURL("https://media.example.com/old.jpg").SaveX(ctx)

	nv, err := s.Redraw(ctx, tid, old.ID)
	if err != nil {
		t.Fatalf("redraw a failed poster: %v", err)
	}
	if nv.Status != StatusQueued || nv.Kind != KindPoster || nv.Format != "1080x1920" || nv.Tier != "premium" || nv.BriefID != b.ID {
		t.Fatalf("new version = %+v", nv)
	}
	for k, want := range map[string]string{"prompt": "A jar of shea butter", "headline": "Soft skin", "subline": "All day", "price": "KES 850", "cta": "Order on WhatsApp", "layout": "benefits", "accent_word": "Soft"} {
		if got := str(nv.Copy[k]); got != want {
			t.Errorf("copy %s = %q, want %q", k, got, want)
		}
	}
	if p := strs(nv.Copy["points"]); len(p) != 2 || p[0] != "Helps dry skin" {
		t.Errorf("points = %v", p)
	}
	if strs(nv.Metadata["photo_urls"])[0] != "https://example.com/jar.jpg" || len(strs(nv.Metadata[metaTactics])) != 1 ||
		len(strs(nv.Metadata[metaBrandImageKeys])) != 1 || str(nv.Metadata["redraw_of"]) != old.ID.String() {
		t.Errorf("metadata not carried: %v", nv.Metadata)
	}
	if _, err := db.CreativeVersion.Get(ctx, old.ID); !ent.IsNotFound(err) {
		t.Fatalf("the old poster is still there: %v", err)
	}
	if n := db.CreativeAsset.Query().Where(creativeasset.VersionID(old.ID)).CountX(ctx); n != 0 || len(files.deleted) != 1 {
		t.Fatalf("assets left %d, files deleted %v", n, files.deleted)
	}
	if n := db.AuditLog.Query().Where(auditlog.TenantID(tid), auditlog.Event(AuditVersionRedrawn)).CountX(ctx); n != 1 {
		t.Errorf("audit events = %d", n)
	}

	// An approved poster that was scheduled stays; once the post is cancelled it may be redrawn.
	db.CreativeVersion.UpdateOneID(nv.ID).SetStatus(StatusApproved).SetApprovedAt(time.Now()).ExecX(ctx)
	a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(nv.ID).SetKind("image").
		SetStorageKey("k/new.jpg").SetURL("https://media.example.com/new.jpg").SaveX(ctx)
	job := db.PublishJob.Create().SetTenantID(tid).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).
		SetPlatform("facebook").SetScheduledAt(time.Now().Add(time.Hour)).SetDedupeKey(uuid.NewString()).SaveX(ctx)
	if _, err := s.Redraw(ctx, tid, nv.ID); !errors.Is(err, ErrPosterInUse) {
		t.Fatalf("a scheduled poster must stay, got %v", err)
	}
	db.PublishJob.UpdateOneID(job.ID).SetStatus("cancelled").ExecX(ctx)
	again, err := s.Redraw(ctx, tid, nv.ID)
	if err != nil {
		t.Fatalf("an approved, unposted poster may be redrawn: %v", err)
	}
	if _, err := db.CreativeVersion.Get(ctx, nv.ID); !ent.IsNotFound(err) {
		t.Fatal("the approved poster was not deleted")
	}

	// A poster still being made is not redrawn.
	if _, err := s.Redraw(ctx, tid, again.ID); !errors.Is(err, ErrRedrawBusy) {
		t.Fatalf("a queued poster must not be redrawn, got %v", err)
	}
}

// A moving poster is redrawn through the motion path from the same source poster with the same
// motion, length and quality; the old clip is deleted, a scheduled one is kept, and one whose source
// poster is gone answers a clear 400.
func TestRedrawMotionPoster(t *testing.T) {
	db := openDB(t)
	files := &fakeFiles{}
	s := NewService(db, zap.NewNop()).WithFiles(files)
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	t.Cleanup(func() {
		_, _ = db.PublishJob.Delete().Where(publishjob.TenantID(tid)).Exec(context.Background())
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantID(tid)).Exec(context.Background())
	})

	src := finishedPoster(t, s, tid, b)
	old, err := s.CreateMotion(ctx, tid, src.ID, MotionInput{Prompt: "steam rising", Seconds: 7, Tier: "premium"})
	if err != nil {
		t.Fatal(err)
	}
	db.CreativeVersion.UpdateOneID(old.ID).SetStatus(StatusFailed).SetError("clip route down").ExecX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(old.ID).SetKind("video").
		SetStorageKey("k/old.mp4").SetURL("https://media.example.com/old.mp4").SaveX(ctx)

	nv, err := s.Redraw(ctx, tid, old.ID)
	if err != nil {
		t.Fatalf("redraw a failed moving poster: %v", err)
	}
	if nv.Kind != KindVideo || nv.Status != StatusQueued || nv.ParentVersionID == nil || *nv.ParentVersionID != src.ID ||
		nv.Tier != "premium" || intOf(nv.Metadata["seconds"]) != 7 || str(nv.Metadata["motion_prompt"]) != "steam rising" ||
		str(nv.Metadata["redraw_of"]) != old.ID.String() || str(nv.Metadata["scene_url"]) == "" {
		t.Fatalf("new moving poster = %+v", nv)
	}
	if _, err := db.CreativeVersion.Get(ctx, old.ID); !ent.IsNotFound(err) {
		t.Fatalf("the old moving poster is still there: %v", err)
	}
	if len(files.deleted) != 1 {
		t.Fatalf("files deleted %v", files.deleted)
	}

	// A scheduled moving poster stays.
	db.CreativeVersion.UpdateOneID(nv.ID).SetStatus(StatusApproved).SetApprovedAt(time.Now()).ExecX(ctx)
	a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(nv.ID).SetKind("video").
		SetStorageKey("k/new.mp4").SetURL("https://media.example.com/new.mp4").SaveX(ctx)
	db.PublishJob.Create().SetTenantID(tid).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).
		SetPlatform("facebook").SetScheduledAt(time.Now().Add(time.Hour)).SetDedupeKey(uuid.NewString()).SaveX(ctx)
	if _, err := s.Redraw(ctx, tid, nv.ID); !errors.Is(err, ErrPosterInUse) {
		t.Fatalf("a scheduled moving poster must stay, got %v", err)
	}

	// The source poster is gone: nothing to make the same clip from.
	orphan, err := s.CreateMotion(ctx, tid, src.ID, MotionInput{})
	if err != nil {
		t.Fatal(err)
	}
	db.CreativeVersion.UpdateOneID(orphan.ID).SetStatus(StatusFailed).ExecX(ctx)
	db.CreativeAsset.Delete().Where(creativeasset.VersionID(src.ID)).ExecX(ctx)
	db.CreativeVersion.DeleteOneID(src.ID).ExecX(ctx)
	if _, err := s.Redraw(ctx, tid, orphan.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a moving poster without its source: %v", err)
	}
}
