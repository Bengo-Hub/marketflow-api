package adsetup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
)

// One tall video fills the tall, the wide and the square place of an ad group: the video itself and
// two copies, each made first and sent on a later turn.
func TestMissingShapesAreMade(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	tn := db.Tenant.UpdateOneID(tid).SetBusinessType("software").SaveX(ctx)
	f := &videoGoogle{state: "UPLOADED", groups: `{"results":[{"assetGroup":{"id":"44","name":"School ERP"},"campaign":{"id":"7","name":"School ERP leads"}}]}`}
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	now := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	var made []string
	var about creative.PanelAbout
	ready := false
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise, adtier.AssetUploads)}, Logger: zap.NewNop(),
		Now: func() time.Time { return now },
		PanelCopy: func(_ context.Context, src *ent.CreativeAsset, format string, ab creative.PanelAbout) (*ent.CreativeAsset, error) {
			made, about = append(made, format), ab
			if !ready {
				return nil, creative.ErrPanelPending
			}
			return db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(src.VersionID).SetKind(creative.AssetRendition).SetStorageKey(uuid.NewString()).
				SetURL(srv.URL + "/v.mp4").SetWidth(1920).SetHeight(1080).SetDurationMs(src.DurationMs).SetBytes(11).Save(ctx)
		}}
	p := Profile{Offers: []ProfileOffer{{Name: "School ERP", ImageURL: "https://x.example/erp.jpg"}, {Name: "Holiday robotics"}}}
	studioVideo(ctx, db, tid, "School ERP fees on time", srv.URL+"/v.mp4", 1080, 1920, 30_000)
	studioVideo(ctx, db, tid, "Holiday robotics for children", srv.URL+"/v.mp4", 1920, 1080, 30_000) // nothing advertises it
	groups, err := ads.AssetGroups(ctx, a.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second day adds nothing
		if err := o.adVideos(ctx, ads, a, tn, groups, p); err != nil {
			t.Fatal(err)
		}
	}
	rows := adVideoRows(ctx, db, tid)
	var got []string
	byPanel := map[string]*ent.AuditLog{}
	for _, r := range rows {
		c := changeOf(r)
		v, _ := adVideoOf(c)
		got = append(got, c.Points[0])
		byPanel[v.Panel] = r
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"Square video, 30 seconds long, made from your tall one", "Tall video, 30 seconds long", "Wide video, 30 seconds long, made from your tall one"}) {
		t.Fatalf("queued %v", got)
	}

	step := func() Change {
		t.Helper()
		row := db.AuditLog.GetX(ctx, byPanel["1920x1080"].ID)
		c := changeOf(row)
		v, _ := adVideoOf(c)
		if err := o.stepVideo(ctx, ads, a, tn, row, c, v); err != nil {
			t.Fatal(err)
		}
		return changeOf(db.AuditLog.GetX(ctx, row.ID))
	}
	if c := step(); c.Status != ChangeApproved || len(f.files) != 0 || c.Undo["panel"] != "1920x1080" || about.Offer != "School ERP" || about.PhotoURL != "https://x.example/erp.jpg" {
		t.Fatalf("while the copy is made: %+v, about %+v, sent %d", c, about, len(f.files))
	}
	ready = true
	if c := step(); c.Status != ChangeApproved || len(f.files) != 1 || c.Undo["panel"] != nil || c.Undo["upload"] == nil {
		t.Fatalf("the copy is sent: %+v, sent %d", c, len(f.files))
	}
	if step(); len(made) != 2 || !slices.Equal(made, []string{"1920x1080", "1920x1080"}) {
		t.Fatalf("copies asked for %v", made)
	}

	// A copy that cannot be made ends its record with the reason.
	o.PanelCopy = func(context.Context, *ent.CreativeAsset, string, creative.PanelAbout) (*ent.CreativeAsset, error) {
		return nil, errors.Join(creative.ErrPanelRefused, errors.New("no disk"))
	}
	row := byPanel["1080x1080"]
	c := changeOf(row)
	v, _ := adVideoOf(c)
	if err := o.stepVideo(ctx, ads, a, tn, row, c, v); err == nil {
		t.Fatal("a refused copy")
	}
	if c = changeOf(db.AuditLog.GetX(ctx, row.ID)); c.Status != ChangeFailed || !strings.Contains(c.Error, "no disk") || len(f.files) != 1 {
		t.Fatalf("refused copy %+v", c)
	}
}

// What stops a copy: a shape that is there, a video the owner took out, a record of the copy, and a
// video about something else.
func TestMissingShapes(t *testing.T) {
	tn := &ent.Tenant{Name: "Shop"}
	open := []google.AssetGroup{{ID: "1", Name: "School ERP", CampaignID: "7"}, {ID: "2", Name: "School ERP fees", CampaignID: "8"}}
	id := uuid.New()
	tall := shapedVideo{adVideo: adVideo{AssetID: uuid.NewString(), Name: "Fees", Topics: []string{"School ERP"}}, shape: "vertical", version: id, width: 1080, height: 1920, seconds: 30}
	other := tall
	other.Topics, other.version = []string{"Holiday robotics"}, uuid.New()
	shapes := func(have, bases []shapedVideo, known map[string]string) []string {
		var out []string
		for s, picks := range missingShapes(tn, open, have, bases, known) {
			for range picks {
				out = append(out, s)
			}
		}
		slices.Sort(out)
		return out
	}
	if got := shapes([]shapedVideo{tall}, []shapedVideo{tall}, nil); !slices.Equal(got, []string{"landscape", "square"}) {
		t.Fatalf("one copy a shape for both groups: %v", got)
	}
	if got := missingShapes(tn, open, []shapedVideo{tall}, []shapedVideo{tall}, nil)["landscape"][0].c; got.CampaignID != "" {
		t.Fatalf("a copy for two campaigns shows on each: %q", got.CampaignID)
	}
	wide := tall
	wide.shape = "landscape"
	if got := shapes([]shapedVideo{tall, wide}, []shapedVideo{tall}, nil); !slices.Equal(got, []string{"square"}) {
		t.Fatalf("with a wide one: %v", got)
	}
	if got := shapes(nil, []shapedVideo{tall}, map[string]string{adVideoKey(id, "vertical"): ChangeUndone}); len(got) != 0 {
		t.Fatalf("taken out by the owner: %v", got)
	}
	if got := shapes(nil, []shapedVideo{tall}, map[string]string{adVideoKey(id, "square"): ChangeFailed}); len(got) != 0 {
		t.Fatalf("after a refusal: %v", got)
	}
	if got := shapes([]shapedVideo{other}, []shapedVideo{other}, nil); len(got) != 0 {
		t.Fatalf("about something else: %v", got)
	}
}
