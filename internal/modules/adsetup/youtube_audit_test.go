package adsetup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// fakeYouTube answers the Data API calls the audit makes, in the documented shapes, and keeps the
// writes it received.
type fakeYouTube struct {
	mu        sync.Mutex
	videos    map[string]map[string]any
	updates   []map[string]any // videos.update bodies
	playlists []map[string]any
	items     []string // playlistItems.insert video ids
	deleted   []string // playlistItems.delete ids
	refuse    bool
	auth      string
}

func (f *fakeYouTube) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/videos":
			var items []any
			for _, id := range strings.Split(r.URL.Query().Get("id"), ",") {
				if v, ok := f.videos[id]; ok {
					items = append(items, v)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case r.Method == http.MethodPut && r.URL.Path == "/videos":
			if f.refuse {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"The request cannot be completed because you have exceeded your quota.","errors":[{"reason":"quotaExceeded"}]}}`))
				return
			}
			snip, _ := body["snippet"].(map[string]any)
			if snip["title"] == nil || snip["categoryId"] == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.updates = append(f.updates, body)
			v := f.videos[body["id"].(string)]
			vs := v["snippet"].(map[string]any)
			vs["description"], vs["tags"] = snip["description"], snip["tags"]
			_ = json.NewEncoder(w).Encode(body)
		case r.Method == http.MethodGet && r.URL.Path == "/playlists":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": f.playlists})
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			p := map[string]any{"id": "PL1", "snippet": body["snippet"]}
			f.playlists = append(f.playlists, p)
			_ = json.NewEncoder(w).Encode(p)
		case r.Method == http.MethodPost && r.URL.Path == "/playlistItems":
			snip, _ := body["snippet"].(map[string]any)
			res, _ := snip["resourceId"].(map[string]any)
			f.items = append(f.items, res["videoId"].(string))
			_, _ = w.Write([]byte(`{"id":"PI-` + res["videoId"].(string) + `"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/playlistItems":
			f.deleted = append(f.deleted, r.URL.Query().Get("id"))
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func ytVideoJSON(id, title, desc, duration, caption string, tags []any) map[string]any {
	return map[string]any{"id": id,
		"snippet":        map[string]any{"title": title, "description": desc, "tags": tags, "categoryId": "22", "channelId": "UC1"},
		"contentDetails": map[string]any{"duration": duration, "caption": caption}}
}

type ytFixture struct {
	db  *ent.Client
	ctx context.Context
	a   *ent.ConnectedAccount
	h   *Handler
	o   *AutoOptimiser
	f   *fakeYouTube
}

func newYTFixture(t *testing.T) *ytFixture {
	t.Helper()
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Mama Fees").SetSlug("yt-" + tid.String()[:8]).SetBusinessType("generic").SetMetadata(map[string]any{"booking_enabled": false}).ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeYouTube).SetPlatform("youtube").SetExternalID("UC1").
		SetStatus("active").SetDisplayName("Mama Fees").SaveX(ctx)
	now := time.Now()
	for i, j := range []struct {
		vid, caption string
		meta         map[string]any
	}{
		{"v1", "School fees made simple #fees #nairobi", nil},
		{"v2", "How we work", map[string]any{"youtube": map[string]any{"playlist_ids": []any{"PLmine"}}}},
	} {
		c := db.PublishJob.Create().SetTenantID(tid).SetAssetID(uuid.New()).SetConnectedAccountID(a.ID).SetPlatform("youtube").
			SetCaption(j.caption).SetScheduledAt(now).SetStatus("published").SetDedupeKey(uuid.NewString()).
			SetExternalID(j.vid).SetPublishedAt(now.Add(-time.Duration(i+1) * time.Hour))
		if j.meta != nil {
			c.SetMetadata(j.meta)
		}
		c.ExecX(ctx)
	}
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.PublishJob.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.Tenant.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("id", tid)) }).Exec(ctx)
	})
	f := &fakeYouTube{videos: map[string]map[string]any{
		// A Short with a placeholder title, no link, no tags and no captions.
		"v1": ytVideoJSON("v1", "New video", "School fees made simple", "PT45S", "false", nil),
		// A 5 minute video with the link, tags and captions, but no chapters.
		"v2": ytVideoJSON("v2", "How we work", "See https://portal.test/f/fees", "PT5M2S", "true", []any{"fees"}),
	}}
	srv := f.server(t)
	h := &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise)}
	o := &AutoOptimiser{H: h, Logger: zap.NewNop(), YouTubeAPI: srv.URL, Portal: "https://portal.test",
		YouTubeToken: func(context.Context, *ent.ConnectedAccount) (string, error) { return "yt-token", nil },
		LeadPage:     func(context.Context, *ent.Tenant) string { return "https://portal.test/f/fees" }}
	h.Auto = o
	return &ytFixture{db: db, ctx: ctx, a: a, h: h, o: o, f: f}
}

// The audit adds the action link and tags in one update and puts an unsorted video in the
// business's playlist, both with Undo; titles, captions, chapters and thumbnails are steps; a
// second run sends nothing; Undo puts the old text back and takes the video out of the playlist.
func TestYouTubeAuditFixesStepsAndUndo(t *testing.T) {
	x := newYTFixture(t)
	for i := 0; i < 2; i++ {
		if err := x.o.RunAccount(x.ctx, x.a); err != nil {
			t.Fatal(err)
		}
	}
	if x.f.auth != "Bearer yt-token" {
		t.Fatalf("auth %q", x.f.auth)
	}
	tn := x.db.Tenant.GetX(x.ctx, x.a.TenantID)
	link := x.o.destination(x.ctx, tn, x.o.leadPageOf(x.ctx, tn), "New video", "", "youtube", "organic")
	if !strings.Contains(link, "utm_source=youtube") && !strings.HasPrefix(link, "https://portal.test/") {
		t.Fatalf("link %q", link)
	}
	// One update, on v1 only (v2 already has the lead page and tags).
	if len(x.f.updates) != 1 || x.f.updates[0]["id"] != "v1" {
		t.Fatalf("updates %+v", x.f.updates)
	}
	snip := x.f.updates[0]["snippet"].(map[string]any)
	tags, _ := snip["tags"].([]any)
	if !strings.Contains(snip["description"].(string), link) || len(tags) != 3 || tags[0] != "Mama Fees" || tags[1] != "fees" || snip["title"] != "New video" {
		t.Fatalf("snippet %+v", snip)
	}
	// v1 goes in the new business playlist; v2 was put in the person's own playlist.
	if len(x.f.playlists) != 1 || len(x.f.items) != 1 || x.f.items[0] != "v1" {
		t.Fatalf("playlists %+v items %v", x.f.playlists, x.f.items)
	}
	got := metaChanges(t, x.db, x.ctx, x.a)
	m, pl := got["yt_meta:v1"], got["yt_playlist:v1"]
	if m.Status != ChangeApplied || !m.CanUndo || m.Units != 50 || m.Platform != "youtube" {
		t.Fatalf("metadata %+v", m)
	}
	if pl.Status != ChangeApplied || !pl.CanUndo || pl.Units != 100 {
		t.Fatalf("playlist %+v", pl)
	}
	for _, k := range []string{"yt_check:v1:title", "yt_check:v1:captions", "yt_check:v2:chapters", "yt_check:v2:thumbnail"} {
		if c := got[k]; c.Status != ChangeManual || len(c.Steps) == 0 || len(c.Links) != 1 {
			t.Fatalf("%s: %+v", k, c)
		}
	}
	if len(got) != 6 {
		t.Fatalf("changes %d: %+v", len(got), got)
	}
	if left := x.o.ytUnitsLeft(x.ctx); left != 2000-150 {
		t.Fatalf("units left %d", left)
	}
	// The campaign page reads the audit by platform, without the channel's id; Undo data stays on
	// the server, and a made-up platform is refused.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ads-setup/optimise?platform=youtube", nil)
	req.Header.Set("X-Tenant-ID", x.a.TenantID.String())
	rec := httptest.NewRecorder()
	x.h.OptimiseLog(rec, req)
	var page struct {
		Changes []Change `json:"changes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || len(page.Changes) != 6 {
		t.Fatalf("log %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range page.Changes {
		if c.Platform != "youtube" || len(c.Undo) != 0 {
			t.Fatalf("listed %+v", c)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/ads-setup/optimise?platform=myspace", nil)
	req.Header.Set("X-Tenant-ID", x.a.TenantID.String())
	rec = httptest.NewRecorder()
	if x.h.OptimiseLog(rec, req); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad platform %d", rec.Code)
	}

	// The owner fixes the title in Studio: the step clears on the next run.
	x.f.videos["v1"]["snippet"].(map[string]any)["title"] = "School fees in Nairobi, paid in parts"
	if err := x.o.RunAccount(x.ctx, x.a); err != nil {
		t.Fatal(err)
	}
	if c := metaChanges(t, x.db, x.ctx, x.a)["yt_check:v1:title"]; c.Status != ChangeResolved {
		t.Fatalf("title step %+v", c)
	}

	// Undo puts the description and tags back, and takes v1 out of the playlist.
	row := x.db.AuditLog.Query().Where(auditlog.SubjectIDEQ(x.a.ID), payloadIs("key", "yt_meta:v1")).OnlyX(x.ctx)
	c, err := x.h.Decide(x.ctx, x.a.TenantID, row.ID, "undo", "owner@example.test")
	if err != nil || c.Status != ChangeUndone || c.CanUndo {
		t.Fatalf("undo metadata %+v %v", c, err)
	}
	last := x.f.updates[len(x.f.updates)-1]["snippet"].(map[string]any)
	if last["description"] != "School fees made simple" || len(last["tags"].([]any)) != 0 || last["title"] != "School fees in Nairobi, paid in parts" {
		t.Fatalf("undo sent %+v", last)
	}
	row = x.db.AuditLog.Query().Where(auditlog.SubjectIDEQ(x.a.ID), payloadIs("key", "yt_playlist:v1")).OnlyX(x.ctx)
	if c, err := x.h.Decide(x.ctx, x.a.TenantID, row.ID, "undo", ""); err != nil || c.Status != ChangeUndone || len(x.f.deleted) != 1 || x.f.deleted[0] != "PI-v1" {
		t.Fatalf("undo playlist %+v %v %v", c, err, x.f.deleted)
	}
	// An undone fix is not made again.
	n := len(x.f.updates)
	if err := x.o.RunAccount(x.ctx, x.a); err != nil {
		t.Fatal(err)
	}
	if len(x.f.updates) != n || len(x.f.items) != 1 {
		t.Fatal("an undone fix was made again")
	}
}

// The daily budget holds: with 0 units nothing is written and nothing is logged as tried; a refusal
// is kept with YouTube's reason; without the plan nothing is read.
func TestYouTubeAuditBudgetRefusalAndPlan(t *testing.T) {
	x := newYTFixture(t)
	x.h.Gate = gateWith()
	if err := x.o.RunAccount(x.ctx, x.a); err != nil || len(metaChanges(t, x.db, x.ctx, x.a)) != 0 {
		t.Fatalf("ran without the plan: %v", err)
	}
	x.h.Gate = gateWith(adtier.AutoOptimise)
	if err := svcconfig.SetPlatform(x.ctx, x.db, KeyYouTubeDailyUnits, "0", "test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svcconfig.SetPlatform(x.ctx, x.db, KeyYouTubeDailyUnits, "2000", "test") })
	if err := x.o.RunAccount(x.ctx, x.a); err != nil {
		t.Fatal(err)
	}
	got := metaChanges(t, x.db, x.ctx, x.a)
	if len(x.f.updates) != 0 || len(x.f.items) != 0 || len(x.f.playlists) != 0 {
		t.Fatalf("wrote with no budget: %v %v", x.f.updates, x.f.items)
	}
	if _, ok := got["yt_meta:v1"]; ok {
		t.Fatal("a fix was logged without budget")
	}
	if c := got["yt_check:v1:captions"]; c.Status != ChangeManual {
		t.Fatalf("steps still show without budget: %+v", c)
	}
	_ = svcconfig.SetPlatform(x.ctx, x.db, KeyYouTubeDailyUnits, "2000", "test")
	x.f.refuse = true
	if err := x.o.RunAccount(x.ctx, x.a); err != nil {
		t.Fatal(err)
	}
	if c := metaChanges(t, x.db, x.ctx, x.a)["yt_meta:v1"]; c.Status != ChangeFailed || !strings.Contains(c.Error, "quotaExceeded") {
		t.Fatalf("refusal %+v", c)
	}
	// Try again sends it once more.
	x.f.refuse = false
	row := x.db.AuditLog.Query().Where(auditlog.SubjectIDEQ(x.a.ID), payloadIs("key", "yt_meta:v1")).OnlyX(x.ctx)
	if c, err := x.o.RetryOne(x.ctx, x.a, row); err != nil || c.Status != ChangeApplied {
		t.Fatalf("try again %+v %v", c, err)
	}
}

// The audit once put the newest lead page under every video. It takes such a link out again when
// the page is about something else than the video, once and with Undo, and leaves the video's own
// lead page alone (Codevertex's tech hub video, 2026-12-28).
func TestYouTubeWrongLinkIsTakenOut(t *testing.T) {
	x := newYTFixture(t)
	x.o.LeadPage = nil
	tid := x.a.TenantID
	t.Cleanup(func() { _, _ = x.db.Funnel.Delete().Where(funnel.TenantID(tid)).Exec(x.ctx) })
	urls := map[string]string{}
	for _, f := range [][2]string{{"fees", "School fees"}, {"c9", "Forever C9 Combo"}} {
		slug := f[0] + "-" + tid.String()[:8]
		urls[f[0]] = "https://portal.test/f/" + slug
		x.db.Funnel.Create().SetTenantID(tid).SetName("Ad: " + f[1]).SetSlug(slug).SetStatus("published").SetMetadata(map[string]any{"headline": f[1]}).ExecX(x.ctx)
	}
	v1 := x.f.videos["v1"]["snippet"].(map[string]any)
	v1["title"], v1["description"], v1["tags"] = "School fees made simple", "Pay from your phone.\n"+urls["fees"]+"?utm_source=social\n\n#fees\n\nFind out more: "+urls["c9"], []any{"fees"}
	v2 := x.f.videos["v2"]["snippet"].(map[string]any)
	v2["description"] = "How we work\n\nFind out more: " + urls["fees"]
	for id, l := range map[string]string{"v1": urls["c9"], "v2": urls["fees"]} {
		x.o.log(x.ctx, x.a, Change{Kind: KindYouTubeMeta, Key: "yt_meta:" + id, Status: ChangeApplied, Points: []string{ytLinkPoint + l},
			Undo: map[string]any{"video_id": id, "description": "old"}})
	}
	// v2 says nothing about school fees, but its caption does.
	x.db.PublishJob.Update().Where(publishjob.TenantIDEQ(tid), publishjob.ExternalIDEQ("v2")).SetCaption("How we collect school fees").ExecX(x.ctx)
	for i := 0; i < 2; i++ {
		if err := x.o.RunAccount(x.ctx, x.a); err != nil {
			t.Fatal(err)
		}
	}
	if len(x.f.updates) != 1 || x.f.updates[0]["id"] != "v1" {
		t.Fatalf("updates %+v", x.f.updates)
	}
	if got := x.f.updates[0]["snippet"].(map[string]any)["description"]; got != "Pay from your phone.\n"+urls["fees"]+"?utm_source=social\n\n#fees" {
		t.Fatalf("description %q", got)
	}
	if c := metaChanges(t, x.db, x.ctx, x.a)["yt_wrong_link:v1"]; c.Status != ChangeApplied || !c.CanUndo || !strings.Contains(c.Points[0], urls["c9"]) {
		t.Fatalf("change %+v", c)
	}
}

func TestISODurationAndTags(t *testing.T) {
	for in, want := range map[string]time.Duration{"PT45S": 45 * time.Second, "PT5M2S": 5*time.Minute + 2*time.Second, "PT1H": time.Hour, "P1DT1M": 24*time.Hour + time.Minute} {
		if got := isoDuration(in); got != want {
			t.Errorf("%s: %v", in, got)
		}
	}
	if got := videoTags("Fees #fees #Fees #nairobi <b>", "Mama, Fees"); strings.Join(got, "|") != "Mama Fees|fees|nairobi" {
		t.Fatalf("tags %q", got)
	}
	if !hasLink("Book: https://portal.test/f/fees?utm_source=x", "https://portal.test/f/fees?utm_source=youtube") || hasLink("nothing", "https://portal.test/f/fees") {
		t.Fatal("hasLink")
	}
}
