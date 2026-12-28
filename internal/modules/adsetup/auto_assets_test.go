package adsetup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

func gateWith(features ...string) *adtier.Gate {
	return &adtier.Gate{Ents: func(context.Context, string) *subscriptions.Entitlements {
		return &subscriptions.Entitlements{Features: features}
	}}
}

func TestVideoShapeAndFingerprint(t *testing.T) {
	for _, c := range []struct {
		w, h int
		want string
	}{{1920, 1080, "landscape"}, {1080, 1920, "vertical"}, {1080, 1080, "square"}, {1080, 1350, "vertical"}, {0, 10, ""}} {
		if got := videoShape(c.w, c.h); got != c.want {
			t.Errorf("videoShape(%d, %d) = %q, want %q", c.w, c.h, got, c.want)
		}
	}
	if fingerprint([]string{"b", "a"}) != fingerprint([]string{"a", "b"}) || fingerprint([]string{"a"}) == fingerprint([]string{"b"}) {
		t.Fatal("fingerprint is not stable by content")
	}
}

// The campaign page counts ours and Google's per field type against Google's limits.
func TestAssetsView(t *testing.T) {
	groups := []google.GroupDetail{{ID: "6779714290", Name: "Asset Group 1 (lead page)", AdStrength: "AVERAGE", Assets: []google.AssetRow{
		{FieldType: "YOUTUBE_VIDEO", Source: google.SourceOurs}, {FieldType: "YOUTUBE_VIDEO", Source: google.SourceOurs},
		{FieldType: "YOUTUBE_VIDEO", Source: google.SourceGoogle}, {FieldType: "MARKETING_IMAGE", Source: google.SourceGoogle},
		{FieldType: "BUSINESS_NAME", Source: google.SourceOurs}}}}
	signals := []google.Signal{{GroupID: "6779714290", Theme: "school erp", ApprovalStatus: "APPROVED"},
		{GroupID: "6779714290", Theme: "best erp", ApprovalStatus: "DISAPPROVED", DisapprovalReasons: []string{"superlative"}},
		{GroupID: "6779714290", Audience: "customers/1/audiences/9"}, {GroupID: "other", Theme: "x"}}
	v := assetsView(groups, signals, nil)
	if len(v) != 1 {
		t.Fatalf("%+v", v)
	}
	g := v[0]
	if c := g.Counts["YOUTUBE_VIDEO"]; c.Ours != 2 || c.Google != 1 || c.Limit != 15 {
		t.Fatalf("videos %+v", c)
	}
	if c := g.Counts["MARKETING_IMAGE"]; c.Google != 1 || c.Limit != 20 {
		t.Fatalf("images %+v", c)
	}
	if g.SearchThemes.Count != 2 || g.SearchThemes.Limit != 50 || g.AudienceSignals != 1 || g.SearchThemes.Items[1].DisapprovalReasons[0] != "superlative" {
		t.Fatalf("signals %+v", g)
	}
}

// fakeImages is the Brand images store: it records what was copied and deleted.
type fakeImages struct {
	added   []brandimages.GoogleOrigin
	deleted []string
	fail    error
}

func (f *fakeImages) AddFromGoogle(_ context.Context, _ uuid.UUID, data []byte, g brandimages.GoogleOrigin) (brandimages.View, error) {
	if f.fail != nil {
		return brandimages.View{}, f.fail
	}
	if len(data) == 0 {
		return brandimages.View{}, errors.New("empty")
	}
	f.added = append(f.added, g)
	return brandimages.View{ID: "bi-" + g.AssetID, MadeBy: "google"}, nil
}

func (f *fakeImages) DeleteGoogle(_ context.Context, _ uuid.UUID, ids []string) error {
	f.deleted = append(f.deleted, ids...)
	return nil
}

func m2Tenant(t *testing.T, db *ent.Client, ctx context.Context) (uuid.UUID, *ent.ConnectedAccount) {
	t.Helper()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Codevertex Test").SetSlug("m2-" + tid.String()[:8]).SetBusinessType("saas").
		SetMetadata(map[string]any{"offerings": []any{map[string]any{"name": "School ERP"}, map[string]any{"name": "Fees Management"}}}).ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.PublishJob.Delete().Where(publishjob.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.CreativeAsset.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	return tid, a
}

// A Starter plan (no ads features) gets nothing from the optimiser; a Lite plan gets search themes
// written to assetGroupSignals:mutate with partial failure, and never twice for the same count.
func TestOptimiserPlanGateAndSearchThemes(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	_, a := m2Tenant(t, db, ctx)
	f := &fake{reads: autoReads(), write: `{"results":[{"resourceName":"customers/1/assetGroupSignals/44~1"}]}`}
	// Keyword Planner says both offering names are searched (so they are themes) and which ideas
	// people type; "student login" is about neither offering and never becomes a theme.
	f.reads["generateKeywordIdeas"] = `{"results":[{"text":"school erp","keywordIdeaMetrics":{"avgMonthlySearches":"390"}},` +
		`{"text":"fees management","keywordIdeaMetrics":{"avgMonthlySearches":"70"}},` +
		`{"text":"fees management software","keywordIdeaMetrics":{"avgMonthlySearches":"50"}},` +
		`{"text":"student login","keywordIdeaMetrics":{"avgMonthlySearches":"9000"}}]}`
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith()}, HTTP: srv.Client(), Logger: zap.NewNop()}
	if err := o.runGoogle(ctx, ads, a); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("Starter plan wrote: %v", f.writes)
	}

	o.H.Gate = gateWith(adtier.AutoOptimise)
	_ = o.runGoogle(ctx, ads, a)
	var themes string
	for _, w := range f.writes {
		if strings.Contains(w, "assetGroupSignals:mutate") && strings.Contains(w, "searchTheme") {
			themes = w
		}
	}
	for _, want := range []string{`"partialFailure":true`, `"searchTheme":{"text":"school erp"}`, `"text":"fees management near me"`,
		`"assetGroup":"customers/1/assetGroups/44"`} {
		if !strings.Contains(themes, want) {
			t.Fatalf("themes write lacks %s: %s", want, themes)
		}
	}
	if strings.Contains(themes, "student login") {
		t.Fatalf("a theme about no offering was written: %s", themes)
	}
	// Two services and no search theme read back yet say too little about who buys.
	if strings.Contains(strings.Join(f.writes, "\n"), "customAudiences") {
		t.Fatal("an audience signal was made from two words")
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), payloadIs("kind", KindSearchThemes)).AllX(ctx)
	if len(rows) != 1 || changeOf(rows[0]).Status != ChangeApplied || !changeOf(rows[0]).CanUndo {
		t.Fatalf("themes change %+v", rows)
	}
	n := len(f.writes)
	_ = o.runGoogle(ctx, ads, a)
	for _, w := range f.writes[n:] {
		if strings.Contains(w, "assetGroupSignals") {
			t.Fatalf("themes written twice: %s", w)
		}
	}
	// Undo removes the signals made.
	c, err := ApplyAction(ctx, ads, a.ExternalID, changeOf(rows[0]), "undo", nil)
	if err != nil || c.Status != ChangeUndone || !strings.Contains(f.writes[len(f.writes)-1], `"remove":"customers/1/assetGroupSignals/44~1"`) {
		t.Fatalf("undo %v %+v %s", err, c, f.writes[len(f.writes)-1])
	}
}

// Every plan with the optimiser gets an audience signal made of the group's own search themes, the
// services and the website (owner, 2026-12-28); what the CRM knows comes first on a plan with it.
// A group that has a signal, or whose signal was made before, gets no other.
func TestAudienceSignalOnEveryPlan(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	db.Lead.Create().SetTenantID(tid).SetFirstName("L").SetSource("ad").SetInterest("Exam_Reports").ExecX(ctx)
	t.Cleanup(func() { _, _ = db.Lead.Delete().Where(lead.TenantIDEQ(tid)).Exec(ctx) })
	f := &fake{reads: autoReads(), write: `{"results":[{"resourceName":"customers/1/made/1"}]}`}
	f.reads["asset_group_signal"] = `{"results":[` +
		`{"assetGroup":{"id":"44"},"assetGroupSignal":{"searchTheme":{"text":"school erp"}}},` +
		`{"assetGroup":{"id":"44"},"assetGroupSignal":{"searchTheme":{"text":"fees management near me"}}},` +
		`{"assetGroup":{"id":"55"},"assetGroupSignal":{"audience":{"audience":"customers/1/audiences/9"}}}]}`
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, HTTP: srv.Client(), Logger: zap.NewNop()}
	p := Profile{Website: "https://codevertex.example", Services: []string{"School ERP", "Fees Management"}}
	groups := []google.AssetGroup{{ID: "44", Name: "Main", CampaignID: "7"}, {ID: "55", Name: "Has one", CampaignID: "7"}}

	if err := o.audienceSignals(ctx, ads, a, groups, p, false); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 3 {
		t.Fatalf("one segment, one audience and one signal, for group 44 only: %v", f.writes)
	}
	for _, want := range []string{"customAudiences:mutate", `"keyword":"school erp"`, `"keyword":"fees management near me"`, `"keyword":"fees management"`, `"url":"https://codevertex.example"`} {
		if !strings.Contains(f.writes[0], want) {
			t.Fatalf("segment lacks %s: %s", want, f.writes[0])
		}
	}
	if strings.Contains(f.writes[0], "exam reports") || strings.Count(f.writes[0], `"keyword":"school erp"`) != 1 {
		t.Fatalf("CRM words without the plan, or a word twice: %s", f.writes[0])
	}
	if !strings.Contains(f.writes[2], "assetGroupSignals:mutate") || !strings.Contains(f.writes[2], "assetGroups/44") {
		t.Fatalf("signal %s", f.writes[2])
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise), payloadIs("kind", KindAudience)).AllX(ctx)
	if len(rows) != 1 || changeOf(rows[0]).Status != ChangeApplied || !changeOf(rows[0]).CanUndo {
		t.Fatalf("signal change %+v", rows)
	}
	if err := o.audienceSignals(ctx, ads, a, groups, p, true); err != nil || len(f.writes) != 3 {
		t.Fatalf("a second signal was made: %v %v", err, f.writes)
	}

	// With the CRM on the plan, what leads asked about comes first.
	if err := o.audienceSignals(ctx, ads, a, []google.AssetGroup{{ID: "66", Name: "New", CampaignID: "7"}}, p, true); err != nil || len(f.writes) != 6 {
		t.Fatalf("CRM signal: %v %v", err, f.writes)
	}
	if crm, own := strings.Index(f.writes[3], "exam reports"), strings.Index(f.writes[3], "school erp"); crm < 0 || own < crm {
		t.Fatalf("the CRM's words come first: %s", f.writes[3])
	}
}

// Approved Studio videos are offered once for one Approve; the Approve queues unlisted uploads in
// their own shape on the owner's channel.
func TestOptimiserVideoUploadsApprove(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	yt := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType("youtube_channel").SetPlatform("youtube").SetExternalID("UC1").
		SetStatus("active").SetDisplayName("Channel").SaveX(ctx)
	brief := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("ERP").SaveX(ctx)
	for i, wh := range [][2]int{{1920, 1080}, {1080, 1080}, {1080, 1920}} {
		v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(brief.ID).SetVersionNo(i + 1).SetKind("video").SetTier("template").SetFormat("16x9").
			SetStatus("approved").SetCopy(map[string]any{"headline": "Fees on time"}).SaveX(ctx)
		db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").SetStorageKey("k" + string(rune('a'+i))).
			SetURL("https://files.test/v.mp4").SetWidth(wh[0]).SetHeight(wh[1]).SetDurationMs(20000).SetBytes(1000).ExecX(ctx)
	}
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise, adtier.AssetUploads)}, Logger: zap.NewNop()}
	groups := []google.AssetGroup{{ID: "44", Name: "Main", CampaignID: "7", Count: map[string]int{"YOUTUBE_VIDEO": 3}}}
	if err := o.offerUploads(ctx, a, groups); err != nil {
		t.Fatal(err)
	}
	if err := o.offerUploads(ctx, a, groups); err != nil { // one open approval at a time
		t.Fatal(err)
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindVideoUpload)).AllX(ctx)
	if len(rows) != 1 {
		t.Fatalf("offers %d", len(rows))
	}
	c := changeOf(rows[0])
	if c.Status != ChangePending || c.ApproveLabel != "Upload 3 videos to my YouTube channel (unlisted)" || len(c.Media) != 3 || c.Media[0].Label[:9] != "landscape" {
		t.Fatalf("offer %+v", c)
	}
	// Without the plan feature the Approve is refused with the plan that adds it.
	o.H.Gate = gateWith(adtier.AutoOptimise)
	var pe *PlanError
	if _, err := o.Act(ctx, a, c, "approve"); !errors.As(err, &pe) || pe.Lock.Plan != "Growth" {
		t.Fatalf("approve without the plan: %v", err)
	}
	o.H.Gate = gateWith(adtier.AutoOptimise, adtier.AssetUploads)
	c, err := o.Act(ctx, a, c, "approve")
	if err != nil || c.Status != ChangeApproved {
		t.Fatalf("approve %v %+v", err, c)
	}
	jobs := db.PublishJob.Query().Where(publishjob.TenantIDEQ(tid)).AllX(ctx)
	if len(jobs) != 3 {
		t.Fatalf("jobs %d", len(jobs))
	}
	for _, j := range jobs {
		y, _ := j.Metadata["youtube"].(map[string]any)
		if j.ConnectedAccountID != yt.ID || j.Platform != "youtube" || y["privacy"] != "unlisted" || y["keep_shape"] != true ||
			j.Metadata["purpose"] != "google_ads" || j.Metadata["made_for_kids"] != false {
			t.Fatalf("job %+v", j)
		}
	}
	// Uploaded videos are not offered again.
	rows[0].Update().SetPayload(c.payload()).ExecX(ctx)
	_ = o.offerUploads(ctx, a, groups)
	if n := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindVideoUpload)).CountX(ctx); n != 1 {
		t.Fatalf("offered again: %d", n)
	}
}

// Google-made pictures: offered for Approve by default; the Approve copies them into Brand images
// (Undo deletes them); in automatic mode they are copied at once; a picture is offered once.
func TestOptimiserGoogleImagesShare(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("jpegbytes")) }))
	defer tls.Close()
	picURL := tls.URL + "/g.jpg"
	reads := autoReads()
	reads["asset_group_asset"] = `{"results":[{"assetGroup":{"id":"44"},"campaign":{"id":"7","name":"Software"},"assetGroupAsset":{"fieldType":"MARKETING_IMAGE","source":"AUTOMATICALLY_CREATED"},` +
		`"asset":{"id":"501","type":"IMAGE","imageAsset":{"fullSize":{"url":"` + picURL + `"}}}}]}`
	f := &fake{reads: reads, write: `{}`}
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	store := &fakeImages{}
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise, adtier.GoogleImages), Images: store, Fetch: tls.Client()},
		Logger: zap.NewNop()}
	if err := o.shareImages(ctx, ads, a); err != nil {
		t.Fatal(err)
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindGoogleImages)).AllX(ctx)
	if len(rows) != 1 || len(store.added) != 0 {
		t.Fatalf("offer rows %d, copied %d", len(rows), len(store.added))
	}
	c := changeOf(rows[0])
	if c.Status != ChangePending || c.ApproveLabel != "Add 1 Google-made picture to Brand images" || c.Media[0].URL != picURL {
		t.Fatalf("offer %+v", c)
	}
	acc := db.ConnectedAccount.GetX(ctx, a.ID)
	if err := o.shareImages(ctx, ads, acc); err != nil { // offered once
		t.Fatal(err)
	}
	c, err := o.Act(ctx, acc, c, "approve")
	if err != nil || c.Status != ChangeApplied || len(store.added) != 1 || store.added[0].CampaignName != "Software" || store.added[0].AssetID != "501" {
		t.Fatalf("approve %v %+v %+v", err, c, store.added)
	}
	c, err = o.Act(ctx, acc, c, "undo")
	if err != nil || c.Status != ChangeUndone || len(store.deleted) != 1 || store.deleted[0] != "bi-501" {
		t.Fatalf("undo %v %+v %v", err, c, store.deleted)
	}
	if n := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindGoogleImages)).CountX(ctx); n != 1 {
		t.Fatalf("offered twice: %d", n)
	}

	// Automatic mode on a fresh account copies at once.
	b := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("2").SetStatus("active").
		SetDisplayName("Second").SaveX(ctx)
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyImagesShare).SetConfigValue(ShareAuto).ExecX(ctx)
	store.added = nil
	if err := o.shareImages(ctx, ads, b); err != nil {
		t.Fatal(err)
	}
	auto := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), auditlog.SubjectIDEQ(b.ID), payloadIs("kind", KindGoogleImages)).AllX(ctx)
	if len(auto) != 1 || changeOf(auto[0]).Status != ChangeApplied || len(store.added) != 1 {
		t.Fatalf("automatic %+v copied %d", auto, len(store.added))
	}
}

// Themes the optimiser added that its rules no longer write (a site page title such as "student
// login", 1 Dec 2026) are taken out as one change with Undo; a theme the owner added stays.
func TestOptimiserPrunesItsOwnUnwantedThemes(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	_, a := m2Tenant(t, db, ctx)
	f := &fake{reads: autoReads(), write: `{"results":[{"resourceName":"customers/1/assetGroupSignals/44~1"}]}`}
	f.reads["generateKeywordIdeas"] = `{"results":[{"text":"school erp","keywordIdeaMetrics":{"avgMonthlySearches":"390"}}]}`
	f.reads["asset_group_signal"] = `{"results":[` +
		`{"assetGroup":{"id":"44"},"assetGroupSignal":{"resourceName":"customers/1/assetGroupSignals/44~9","searchTheme":{"text":"student login"}}},` +
		`{"assetGroup":{"id":"44"},"assetGroupSignal":{"resourceName":"customers/1/assetGroupSignals/44~8","searchTheme":{"text":"parent portal"}}}]}`
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise)}, HTTP: srv.Client(), Logger: zap.NewNop()}
	// The optimiser added 44~9 on an earlier run; 44~8 the owner added in Google Ads.
	o.log(ctx, a, Change{AssetGroupID: "44", Kind: KindSearchThemes, Key: KindSearchThemes + ":44:0", Status: ChangeApplied,
		Undo: map[string]any{"signals": []any{"customers/1/assetGroupSignals/44~9"}}})
	_ = o.runGoogle(ctx, ads, a)
	all := strings.Join(f.writes, "\n")
	if !strings.Contains(all, `"remove":"customers/1/assetGroupSignals/44~9"`) || strings.Contains(all, "44~8") {
		t.Fatalf("prune writes: %s", all)
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), payloadIs("kind", KindThemesPruned)).AllX(ctx)
	if len(rows) != 1 || changeOf(rows[0]).Status != ChangeApplied || len(changeOf(rows[0]).Points) != 1 {
		t.Fatalf("prune change %+v", rows)
	}
	c, err := ApplyAction(ctx, ads, a.ExternalID, changeOf(rows[0]), "undo", nil)
	if err != nil || c.Status != ChangeUndone || !strings.Contains(f.writes[len(f.writes)-1], `"text":"student login"`) {
		t.Fatalf("undo %v %+v %s", err, c, f.writes[len(f.writes)-1])
	}
}

// The tenant's vocabulary (ads.search_themes.vocab) gives an offering its terms, avoid words and
// near me, by the offering's name; "*" covers the whole business.
func TestThemeInputReadsTheVocabulary(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid, a := m2Tenant(t, db, ctx)
	if err := svcconfig.SetTenant(ctx, db, tid, searchthemes.KeyVocab,
		`{"*":{"avoid":["cheap"],"min_monthly":25},"school erp":{"terms":["school management software"],"avoid":["university"],"near_me":false}}`, "test"); err != nil {
		t.Fatal(err)
	}
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop()}
	p := Profile{Name: "Shule", Country: "KE", Offers: []ProfileOffer{{Name: "School ERP"}, {Name: "Fees Management"}}}
	in := o.themeInput(ctx, google.Ads{Base: "http://127.0.0.1:1", Version: "v26"}, a, p) // Keyword Planner unreachable: no volumes
	if in.MinMonthly != 25 || len(in.Avoid) != 1 || in.Avoid[0] != "cheap" || len(in.Offers) != 2 {
		t.Fatalf("input %+v", in)
	}
	erp, fees := in.Offers[0], in.Offers[1]
	if len(erp.Terms) != 1 || erp.Terms[0] != "school management software" || erp.NearMe || len(erp.Avoid) != 1 {
		t.Fatalf("school erp %+v", erp)
	}
	if len(fees.Terms) != 0 || !fees.NearMe {
		t.Fatalf("fees management takes the defaults: %+v", fees)
	}
	if c := searchthemes.Candidates(in); len(c) == 0 || c[0] != "school management software" {
		t.Fatalf("candidates %v", c)
	}
}
