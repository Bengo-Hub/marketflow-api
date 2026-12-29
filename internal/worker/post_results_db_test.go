package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
)

// testReader answers for one made-up platform, so a run never meets posts of other tests on the
// shared local database.
type testReader struct {
	platform string
	figures  map[string]learning.PostFigures
	asked    []string
}

func (r *testReader) Platform() string { return r.platform }

func (r *testReader) Figures(_ context.Context, a publishing.Account, id string) (learning.PostFigures, error) {
	r.asked = append(r.asked, id)
	if a.Token != "tok" {
		return learning.PostFigures{}, errors.New("no token")
	}
	f, ok := r.figures[id]
	if !ok {
		return f, errors.New("no such post")
	}
	return f, nil
}

func seedPlayPosts(t *testing.T, db *ent.Client, tid uuid.UUID) func(play, platform, external string, published time.Time, meta map[string]any) *ent.PublishJob {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = db.PublishJob.Delete().Where(publishjob.TenantID(tid)).Exec(ctx)
		_, _ = db.CreativeAsset.Delete().Where(creativeasset.TenantID(tid)).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantID(tid)).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantID(tid)).Exec(ctx)
	})
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("t").SaveX(ctx)
	n := 0
	return func(play, platform, external string, published time.Time, meta map[string]any) *ent.PublishJob {
		n++
		vm := map[string]any{}
		if play != "" {
			vm[learning.PlayKey] = play
		}
		v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(n).SetKind("video").SetFormat("1080x1920").
			SetStatus("approved").SetMetadata(vm).SaveX(ctx)
		a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").
			SetStorageKey("marketflow/" + tid.String() + "/v.mp4").SetURL("https://media.example.com/v.mp4").SaveX(ctx)
		return db.PublishJob.Create().SetTenantID(tid).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).SetPlatform(platform).
			SetStatus(publishing.StatusPublished).SetExternalID(external).SetScheduledAt(published).SetPublishedAt(published).
			SetDedupeKey(uuid.NewString()).SetMetadata(meta).SaveX(ctx)
	}
}

func TestPostResultsReadsOncePerDayAndBacksOff(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "post-results")
	post := seedPlayPosts(t, db, tid)
	now := time.Now().UTC().Truncate(time.Second)
	platform := "t" + uuid.NewString()[:8]
	good := post("question.pain", platform, "good", now.AddDate(0, 0, -4), map[string]any{"caption": "mine"})
	gone := post("", platform, "gone", now.AddDate(0, 0, -4), nil)
	fresh := post("", platform, "fresh", now.Add(-time.Hour), nil) // too young
	post("", platform, "old", now.AddDate(0, 0, -31), nil)         // past its window
	post("", "tiktok", "other", now.AddDate(0, 0, -4), nil)        // nobody reads it
	r := &testReader{platform: platform, figures: map[string]learning.PostFigures{"good": {Views: 900, Likes: 12, Comments: 3}}}
	job := NewPostResults(db, func(context.Context, string, string) (publishing.Account, error) {
		return publishing.Account{Token: "tok"}, nil
	}, zap.NewNop(), r)
	job.now = func() time.Time { return now }

	if read, failed := job.Tick(ctx); read != 1 || failed != 1 {
		t.Fatalf("first run: read %d failed %d, asked %v", read, failed, r.asked)
	}
	meta := db.PublishJob.GetX(ctx, good.ID).Metadata
	f := learning.FiguresOf(meta)
	if f.Views != 900 || f.Actions() != 15 || f.Play != "question.pain" || f.MadeAt.IsZero() || !f.At.Equal(now) || meta["caption"] != "mine" {
		t.Fatalf("figures beside the publisher's keys: %+v %v", f, meta)
	}
	if f := learning.FiguresOf(db.PublishJob.GetX(ctx, gone.ID).Metadata); f.Tries != 1 || !f.At.IsZero() {
		t.Fatalf("a failed read is counted, not shown as zero: %+v", f)
	}

	if read, failed := job.Tick(ctx); read+failed != 0 {
		t.Fatalf("nothing is due a moment later: %d %d", read, failed)
	}
	db.PublishJob.DeleteOne(fresh).ExecX(ctx) // old enough from here on
	now = now.Add(21 * time.Hour)
	if read, failed := job.Tick(ctx); read != 1 || failed != 0 {
		t.Fatalf("a day later only the good one is due: %d %d %v", read, failed, r.asked)
	}
	now = now.Add(4 * time.Hour)
	if _, failed := job.Tick(ctx); failed != 1 {
		t.Fatalf("the failed one after a day: %v", r.asked)
	}
	if f := learning.FiguresOf(db.PublishJob.GetX(ctx, gone.ID).Metadata); f.Tries != 2 {
		t.Fatalf("tries: %+v", f)
	}

	// The video is deleted, the calendar entry stays: its figures keep their play.
	db.CreativeAsset.Delete().Where(creativeasset.IDEQ(good.AssetID)).ExecX(ctx)
	now = now.Add(24 * time.Hour)
	job.Tick(ctx)
	if f := learning.FiguresOf(db.PublishJob.GetX(ctx, good.ID).Metadata); f.Play != "question.pain" || !f.At.Equal(now) {
		t.Fatalf("play kept: %+v", f)
	}
}

func TestPostResultsWaitDoubles(t *testing.T) {
	day := 24 * time.Hour
	for n, want := range map[int]time.Duration{0: day, 1: day, 2: 2 * day, 3: 4 * day, 7: 64 * day, 50: 64 * day} {
		if got := postResultsWait(n); got != want {
			t.Errorf("%d: %v, want %v", n, got, want)
		}
	}
}

// One pass of the learning loop builds the plays the first time and settles one from its posts.
func TestLearningLoopSettlesPlays(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "plays")
	post := seedPlayPosts(t, db, tid)
	now := time.Now().UTC()
	db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{marketingos.CompetitorScanKey: map[string]any{"competitors": []any{
		map[string]any{"query": "a", "winners": []any{map[string]any{"ad_creative_id": "1", "advertiser": "a", "format": "video",
			"total_days_shown": 60, "score": 60, "tags": map[string]any{"hook_type": "question", "angle": "pain"}}}}}}}).ExecX(ctx)
	l := &LearningLoop{DB: db, Logger: zap.NewNop(), now: func() time.Time { return now }}
	read := func() marketingos.Play {
		t.Helper()
		list := marketingos.ReadPlays(db.Tenant.GetX(ctx, tid).Metadata)
		if len(list) != 1 {
			t.Fatalf("plays: %+v", list)
		}
		return list[0]
	}
	if err := l.playsOf(ctx, tid); err != nil {
		t.Fatal(err)
	}
	if p := read(); p.ID != "question.pain" || p.Status != marketingos.PlayProposed {
		t.Fatalf("built from the research: %+v", p)
	}
	for i, views := range []int64{900, 950, 1000, 300, 310, 320} {
		play := "question.pain"
		if i > 2 {
			play = ""
		}
		j := post(play, "youtube", uuid.NewString(), now.AddDate(0, 0, 1), nil)
		f := learning.PostFigures{Views: views, Likes: 5, Play: play, MadeAt: now.Add(time.Minute), At: now.AddDate(0, 0, 4)}
		if err := learning.SavePostFigures(ctx, db, j.ID, f, now.AddDate(0, 0, 5)); err != nil {
			t.Fatal(err)
		}
	}
	later := now.AddDate(0, 0, 5)
	l.now = func() time.Time { return later }
	if err := l.playsOf(ctx, tid); err != nil {
		t.Fatal(err)
	}
	if p := read(); p.Status != marketingos.PlayWon || p.Uses != 3 || p.Results == "" {
		t.Fatalf("three posts did much better: %+v", p)
	}
}
