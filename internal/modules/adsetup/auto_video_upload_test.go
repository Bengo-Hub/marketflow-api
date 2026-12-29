package adsetup

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
)

// videoGoogle is Google Ads for videos: it takes files, answers their state and takes links.
type videoGoogle struct {
	mu     sync.Mutex
	files  []string // the bytes of each upload
	starts []string // the body that announced each upload
	links  []string // mutate bodies
	undone []string // paths of removals
	state  string   // of every upload
	refuse string   // answered with 400 to a new upload
	groups string   // asset groups running
}

func (g *videoGoogle) server(t *testing.T) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		defer g.mu.Unlock()
		switch p := r.URL.Path; {
		case p == "/v.mp4":
			_, _ = io.WriteString(w, "video bytes")
		case strings.HasSuffix(p, "googleAds:search"):
			switch q := string(b); {
			case strings.Contains(q, "FROM you_tube_video_upload"):
				_, _ = io.WriteString(w, `{"results":[{"youTubeVideoUpload":{"resourceName":"customers/1/youTubeVideoUploads/9","videoId":"vid9","state":"`+g.state+`"}}]}`)
			case strings.Contains(q, "FROM asset_group WHERE"):
				_, _ = io.WriteString(w, g.groups)
			default:
				_, _ = io.WriteString(w, `{}`)
			}
		case strings.Contains(p, "/resumable/upload/"):
			if g.refuse != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"`+g.refuse+`"}}`)
				return
			}
			g.starts = append(g.starts, string(b))
			w.Header().Set("X-Goog-Upload-Url", srv.URL+"/put")
		case p == "/put":
			g.files = append(g.files, string(b))
			_, _ = io.WriteString(w, `{"resourceName":"customers/1/youTubeVideoUploads/9"}`)
		case strings.HasSuffix(p, "googleAds:mutate"):
			g.links = append(g.links, string(b))
			_, _ = io.WriteString(w, `{"mutateOperationResponses":[{"assetResult":{"resourceName":"customers/1/assets/5"}},{"assetGroupAssetResult":{"resourceName":"customers/1/assetGroupAssets/44~5~YOUTUBE_VIDEO"}}]}`)
		default:
			g.undone = append(g.undone, p+" "+string(b))
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// videoProfile is a business with two lines.
var videoProfile = Profile{Offers: []ProfileOffer{{Name: "School ERP"}, {Name: "Holiday robotics"}}}

// studioVideo is an approved Studio video with one file.
func studioVideo(ctx context.Context, db *ent.Client, tid uuid.UUID, title, url string, w, h, ms int) *ent.CreativeVersion {
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle(title).SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video").SetTier("template").SetFormat("16x9").
		SetStatus("approved").SetCopy(map[string]any{"headline": title}).SaveX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").SetStorageKey(v.ID.String()).
		SetURL(url).SetWidth(w).SetHeight(h).SetDurationMs(ms).SetBytes(11).ExecX(ctx)
	return v
}

func adVideoRows(ctx context.Context, db *ent.Client, tid uuid.UUID) []*ent.AuditLog {
	return db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindAdVideo)).Order(ent.Asc(auditlog.FieldOccurredAt)).AllX(ctx)
}

// Approved videos that fit a running ad group go to Google by themselves: queued by the daily run,
// sent, followed until ready, put in the group, and out of everything again on Undo.
func TestVideosGoToGoogleByThemselves(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	tn := db.Tenant.UpdateOneID(tid).SetBusinessType("software").SaveX(ctx)
	f := &videoGoogle{state: "UPLOADED", groups: `{"results":[{"assetGroup":{"id":"44","name":"School ERP"},"campaign":{"id":"7","name":"School ERP leads"}}]}`}
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise, adtier.AssetUploads)}, Logger: zap.NewNop(),
		Now: func() time.Time { return now }}

	studioVideo(ctx, db, tid, "School ERP fees on time", srv.URL+"/v.mp4", 1080, 1920, 30_000)
	studioVideo(ctx, db, tid, "School ERP in one minute", srv.URL+"/v.mp4", 1920, 1080, 60_000)
	studioVideo(ctx, db, tid, "School ERP teaser", srv.URL+"/v.mp4", 1920, 1080, 6_000)              // under 10 seconds
	studioVideo(ctx, db, tid, "Holiday robotics for children", srv.URL+"/v.mp4", 1920, 1080, 30_000) // another business line
	o.log(ctx, a, Change{Kind: KindVideoUpload, Key: KindVideoUpload + ":old", Status: ChangePending, Title: "Old approval"})

	groups, err := ads.AssetGroups(ctx, a.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second day queues nothing twice
		if err := o.adVideos(ctx, ads, a, tn, groups, videoProfile); err != nil {
			t.Fatal(err)
		}
	}
	rows := adVideoRows(ctx, db, tid)
	if len(rows) != 2 {
		t.Fatalf("queued %d", len(rows))
	}
	c := changeOf(rows[0])
	if c.Status != ChangeApproved || c.CanUndo || c.CampaignID != "7" || c.Title != `Sending your video "School ERP in one minute" to Google Ads` || c.Points[0] != "Wide video, 60 seconds long" {
		t.Fatalf("the wide video goes first: %+v", c)
	}
	old := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindVideoUpload)).OnlyX(ctx)
	if changeOf(old).Status != ChangeResolved {
		t.Fatalf("old approval %+v", changeOf(old))
	}

	step := func() Change {
		t.Helper()
		row := db.AuditLog.GetX(ctx, rows[0].ID)
		c := changeOf(row)
		v, ok := adVideoOf(c)
		if !ok {
			t.Fatalf("no video in %+v", c.Undo)
		}
		if err := o.stepVideo(ctx, ads, a, tn, row, c, v); err != nil {
			t.Fatal(err)
		}
		return changeOf(db.AuditLog.GetX(ctx, rows[0].ID))
	}
	if c = step(); c.Status != ChangeApproved || c.Undo["upload"] != "customers/1/youTubeVideoUploads/9" || !slices.Equal(f.files, []string{"video bytes"}) ||
		!strings.Contains(f.starts[0], `"video_title":"School ERP in one minute"`) || !strings.Contains(f.starts[0], "UNLISTED") {
		t.Fatalf("sent %+v %v %v", c, f.files, f.starts)
	}
	if c = step(); c.Status != ChangeApproved || len(f.links) != 0 || len(f.files) != 1 {
		t.Fatalf("Google is still preparing it: %+v %v", c, f.links)
	}
	f.state = "PROCESSED"
	if c = step(); c.Status != ChangeApplied || !c.CanUndo || c.Title != `Added your video "School ERP in one minute" to the ad group "School ERP"` ||
		len(f.links) != 1 || !strings.Contains(f.links[0], `"youtubeVideoId":"vid9"`) || !strings.Contains(f.links[0], "assetGroups/44") {
		t.Fatalf("placed %+v %v", c, f.links)
	}

	// A new ad group gets the ready video on the next daily run, the first one not again.
	f.groups = `{"results":[{"assetGroup":{"id":"44","name":"School ERP"},"campaign":{"id":"7","name":"School ERP leads"}},` +
		`{"assetGroup":{"id":"45","name":"School ERP lead page"},"campaign":{"id":"7","name":"School ERP leads"}},` +
		`{"assetGroup":{"id":"46","name":"School ERP (no videos of ours, Google video test)"},"campaign":{"id":"7","name":"School ERP leads"}}]}`
	if groups, err = ads.AssetGroups(ctx, a.ExternalID); err != nil {
		t.Fatal(err)
	}
	if err := o.adVideos(ctx, ads, a, tn, groups, videoProfile); err != nil || len(f.links) != 2 || !strings.Contains(f.links[1], "assetGroups/45") {
		t.Fatalf("new group: %v %v", err, f.links)
	}

	c = changeOf(db.AuditLog.GetX(ctx, rows[0].ID))
	c, err = ApplyAction(ctx, ads, a.ExternalID, c, "undo", nil)
	if err != nil || c.Status != ChangeUndone || len(f.links) != 2 || len(f.undone) != 2 || !strings.Contains(f.undone[1], "youTubeVideoUploads:remove") {
		t.Fatalf("undo %v %+v %v %v", err, c.Status, f.links, f.undone)
	}
}

// A refusal ends the record with Google's reason, a passing fault is tried again a few times, and a
// deleted video is not sent.
func TestVideoGoogleDoesNotTake(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	tn := db.Tenant.UpdateOneID(tid).SetBusinessType("software").SaveX(ctx)
	f := &videoGoogle{state: "UPLOADED", refuse: "The video title is not allowed", groups: `{"results":[{"assetGroup":{"id":"44","name":"School ERP"},"campaign":{"id":"7","name":"School ERP"}}]}`}
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise, adtier.AssetUploads)}, Logger: zap.NewNop(),
		Now: func() time.Time { return now }}
	groups, err := ads.AssetGroups(ctx, a.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	queue := func(title, url string) *ent.AuditLog {
		t.Helper()
		studioVideo(ctx, db, tid, title, url, 1920, 1080, 30_000)
		if err := o.adVideos(ctx, ads, a, tn, groups, videoProfile); err != nil {
			t.Fatal(err)
		}
		rows := adVideoRows(ctx, db, tid)
		return rows[len(rows)-1]
	}
	step := func(id uuid.UUID) Change {
		row := db.AuditLog.GetX(ctx, id)
		c := changeOf(row)
		v, _ := adVideoOf(c)
		_ = o.stepVideo(ctx, ads, a, tn, row, c, v)
		return changeOf(db.AuditLog.GetX(ctx, id))
	}

	first := queue("School ERP one", srv.URL+"/v.mp4")
	if c := step(first.ID); c.Status != ChangeFailed || !strings.Contains(c.Error, "The video title is not allowed") || c.CanUndo {
		t.Fatalf("refused %+v", c)
	}
	// The same video is not queued again by the daily run, only when the owner asks.
	if err := o.adVideos(ctx, ads, a, tn, groups, videoProfile); err != nil || len(adVideoRows(ctx, db, tid)) != 1 || changeOf(db.AuditLog.GetX(ctx, first.ID)).Status != ChangeFailed {
		t.Fatalf("queued again: %v", err)
	}
	if err := o.adVideos(WithOwnerRetry(ctx), ads, a, tn, groups, videoProfile); err != nil || len(adVideoRows(ctx, db, tid)) != 1 || changeOf(db.AuditLog.GetX(ctx, first.ID)).Status != ChangeApproved {
		t.Fatalf("Try again: %v %+v", err, changeOf(db.AuditLog.GetX(ctx, first.ID)))
	}

	// Storage does not answer: three tries, then the reason.
	f.refuse = ""
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	second := queue("School ERP two", gone.URL+"/v.mp4")
	if c := step(second.ID); c.Status != ChangeApproved || len(c.Attempts) != 1 {
		t.Fatalf("first fault %+v", c)
	}
	step(second.ID)
	if c := step(second.ID); c.Status != ChangeFailed || !strings.Contains(c.Error, "no answer") {
		t.Fatalf("third fault %+v", c)
	}

	// Two refusals in a week hold new videos back.
	step(first.ID) // sent now
	f.state = "REJECTED"
	if c := step(first.ID); c.Status != ChangeFailed || !strings.Contains(c.Error, "rejected") {
		t.Fatalf("rejected %+v", c)
	}
	queue("School ERP three", srv.URL+"/v.mp4")
	if n := len(adVideoRows(ctx, db, tid)); n != 2 {
		t.Fatalf("queued after two refusals: %d", n)
	}
	now = now.Add(8 * 24 * time.Hour)
	third := queue("School ERP four", srv.URL+"/v.mp4")
	db.CreativeAsset.Update().Where(creativeasset.TenantIDEQ(tid)).SetPurgedAt(now).ExecX(ctx)
	if c := step(third.ID); c.Status != ChangeResolved || !strings.Contains(c.Points[len(c.Points)-1], "deleted") {
		t.Fatalf("deleted video %+v", c)
	}
}

// The hourly step takes a video once per turn, leaves one that is not due, and closes one that could
// not be sent for three days.
func TestFollowVideosTurns(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	var id uuid.UUID
	var turns []string
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise)}, Logger: zap.NewNop(), Now: func() time.Time { return now },
		Claim: func(_ context.Context, key string, _ time.Duration) bool {
			if !strings.Contains(key, id.String()) {
				return false // a row of another test on the same database
			}
			turns = append(turns, key[strings.LastIndex(key, ":")+1:])
			return true
		}}
	o.log(ctx, a, Change{Kind: KindAdVideo, Key: KindAdVideo + ":x:square", Status: ChangeApproved, Title: "Sending",
		Undo: adVideo{AssetID: uuid.NewString(), Name: "Clip", Since: now, NextAt: now}.undo()})
	id = adVideoRows(ctx, db, tid)[0].ID
	o.followVideos(ctx)
	o.followVideos(ctx) // not due yet
	if !slices.Equal(turns, []string{"0"}) || changeOf(db.AuditLog.GetX(ctx, id)).Status != ChangeApproved {
		t.Fatalf("turns %v", turns)
	}
	now = now.Add(80 * time.Hour) // the plan never allowed it
	o.followVideos(ctx)
	if c := changeOf(db.AuditLog.GetX(ctx, id)); !slices.Equal(turns, []string{"0", "1"}) || c.Status != ChangeResolved || c.CanUndo {
		t.Fatalf("turns %v, record %+v", turns, c)
	}
}

func TestVideoWait(t *testing.T) {
	total := time.Duration(0)
	for i, want := range []int{1, 1, 2, 4, 8, 12, 12} {
		w := videoWait(i + 1)
		if w != time.Duration(want)*time.Hour-5*time.Minute {
			t.Fatalf("wait %d = %s", i+1, w)
		}
		total += w
	}
	if total < 24*time.Hour {
		t.Fatalf("too many looks in a day: %s", total)
	}
}
