package adsetup

import (
	"context"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// profileRefusal is Google's answer to final_urls on an asset group that sends its clicks to the
// linked Business Profile (asset group 6777445941, 2026-11-30).
const profileRefusal = `{"error":{"code":400,"message":"Request contains an invalid argument.","status":"INVALID_ARGUMENT","details":[` +
	`{"@type":"type.googleapis.com/google.ads.googleads.v26.errors.GoogleAdsFailure","errors":[{"errorCode":{"fieldError":"VALUE_MUST_BE_UNSET"},` +
	`"message":"The field's value must be unset.","location":{"fieldPathElements":[{"fieldName":"operations","index":0},{"fieldName":"update"},{"fieldName":"final_urls"}]}}]}]}}`

func TestGroupChangesOneRecordPerKey(t *testing.T) {
	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rows := []Change{ // newest first, as the log is read
		{ID: "4", At: t0.Add(4 * time.Hour), Key: "google_lead_form:7", Kind: KindLeadForm, Status: ChangePending},
		{ID: "3", At: t0.Add(3 * time.Hour), Key: "google_exclusions:app:all", Kind: KindExclusions, Status: ChangeApplied, Title: "Your ads no longer show in low-quality places"},
		{ID: "2", At: t0.Add(2 * time.Hour), Key: "google_exclusions:app:all", Kind: KindExclusions, Status: ChangeFailed, Error: "timeout"},
		{ID: "1", At: t0.Add(1 * time.Hour), Key: "google_exclusions:app:all", Kind: KindExclusions, Status: ChangeFailed, Error: "INVALID_MOBILE_APP_CATEGORY"},
		{ID: "0", At: t0, Key: "", Kind: KindConversions, Status: ChangeApplied},
	}
	got := groupChanges(rows)
	if len(got) != 3 {
		t.Fatalf("want 3 records, got %d: %+v", len(got), got)
	}
	ex := got[1]
	if ex.ID != "3" || ex.Status != ChangeApplied || len(ex.Attempts) != 2 ||
		ex.Attempts[0].Error != "timeout" || ex.Attempts[1].Error != "INVALID_MOBILE_APP_CATEGORY" {
		t.Fatalf("exclusions record: %+v", ex)
	}
	// A record updated in place keeps its own attempts and sorts by its latest try.
	late := t0.Add(9 * time.Hour)
	again := groupChanges([]Change{
		{ID: "a", At: t0, LastAt: &late, Key: "k1", Status: ChangeFailed, Error: "third", Attempts: []Attempt{{At: t0.Add(time.Hour), Status: ChangeFailed, Error: "second"}}},
		{ID: "b", At: t0.Add(5 * time.Hour), Key: "k2", Status: ChangeApplied},
	})
	if again[0].ID != "a" || len(again[0].Attempts) != 1 {
		t.Fatalf("in-place record: %+v", again)
	}
}

// A refused batch says what was not done and why in plain words, and its pictures open again: the
// signed links kept with the record ended an hour after it was written.
func TestShowRefusedPictures(t *testing.T) {
	tid, other := uuid.New(), uuid.New()
	signed := func(id uuid.UUID) string {
		return "https://store.example/private/marketflow/" + id.String() + "/brand-images/2026/12/a.webp?X-Amz-Expires=3600&X-Amz-Signature=old"
	}
	const refusal = "google ads 400: Request contains an invalid argument. (RESOURCE_LIMIT at mutate_operations.asset_group_asset_operation)"
	h := &Handler{Links: func(id uuid.UUID, keys []string) []string { return []string{"https://store.example/fresh/" + keys[0]} }}
	c := Change{Kind: KindGroupAssets, Key: "google_assets:9:PORTRAIT_MARKETING_IMAGE:1", CampaignID: "7", Status: ChangeFailed, Error: refusal,
		Title: "Added 10 tall pictures to the ad group \"Asset Group 1\"", Undo: map[string]any{"x": 1}, Attempts: []Attempt{{Status: ChangeFailed, Error: refusal}},
		Media: []Media{{URL: "https://app.example/images/gel.jpg"}, {URL: signed(tid)}, {URL: signed(other)}}}
	h.show(&c, "1", tid)
	if c.Title != "Could not add 10 tall pictures to the ad group \"Asset Group 1\"" || strings.Contains(c.Error+c.Attempts[0].Error, "RESOURCE_LIMIT") ||
		!strings.Contains(c.Error, "places left") || c.Undo != nil || len(c.Links) != 1 {
		t.Fatalf("%+v", c)
	}
	if c.Media[0].URL != "https://app.example/images/gel.jpg" || c.Media[2].URL != signed(other) ||
		c.Media[1].URL != "https://store.example/fresh/marketflow/"+tid.String()+"/brand-images/2026/12/a.webp" {
		t.Fatalf("pictures %+v", c.Media)
	}
	done := Change{Kind: KindGroupAssets, Status: ChangeApplied, Title: "Added 1 tall picture to the ad group \"A\""}
	if h.show(&done, "", tid); done.Title != "Added 1 tall picture to the ad group \"A\"" {
		t.Fatalf("an applied change: %s", done.Title)
	}
	for in, want := range map[string]string{
		"google ads 400: Request contains an invalid argument. (ASPECT_RATIO_NOT_ALLOWED at mutate_operations[0].asset_operation)": "Google did not accept it. Google's reason: aspect ratio not allowed.",
		"google ads 401: sign in again": "google ads 401: sign in again",
		"no answer (timeout)":           "no answer (timeout)",
		"":                              "",
	} {
		if got := plainAnswer(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestGuideBusinessProfileIsAManualStep(t *testing.T) {
	c := Change{Kind: KindLeadPage, Key: "google_lead_page:6777445941:https://marketflow.example/book/codevertex", CampaignID: "24538030746",
		Title: "Ads in \"Asset Group 1\" now open your lead page", Status: ChangeFailed, CanUndo: false,
		Error:  "google ads 400: Request contains an invalid argument. (VALUE_MUST_BE_UNSET at operations.update.final_urls)",
		Points: []string{"Was: no final URL on the asset group", "Now: https://marketflow.example/book/codevertex"}}
	guide(&c, "201-895-8413")
	if c.Status != ChangeManual || !strings.Contains(c.Title, "Asset Group 1") || !strings.Contains(c.Error, "Business Profile") {
		t.Fatalf("not a manual step: %+v", c)
	}
	want := map[string]string{
		"Asset groups":      "https://ads.google.com/aw/assetgroups?campaignId=24538030746&__e=2018958413",
		"Old asset group":   "https://ads.google.com/aw/assetgroup/edit?campaignId=24538030746&assetgroupId=6777445941&__e=2018958413",
		"Campaign settings": "https://ads.google.com/aw/campaigns/settings?campaignId=24538030746&__e=2018958413",
	}
	for _, l := range c.Links {
		if want[l.Label] != l.URL {
			t.Errorf("%s: %s", l.Label, l.URL)
		}
		delete(want, l.Label)
	}
	if len(want) != 0 {
		t.Errorf("missing links %v", want)
	}
	steps := strings.Join(c.Steps, " ")
	for _, s := range []string{"New asset group", "https://marketflow.example/book/codevertex", "pause \"Asset Group 1\"", "Final URL expansion"} {
		if !strings.Contains(steps, s) {
			t.Errorf("steps miss %q: %s", s, steps)
		}
	}
	if strings.Contains(strings.ToLower(steps), "unlink") {
		t.Error("Google shows no unlink control on the business profile card")
	}

	f := Change{Kind: KindLeadForm, CampaignID: "7", Status: ChangeFailed, Error: "google ads 400: x (LEAD_FORM_MISSING_AGREEMENT)"}
	guide(&f, "2018958413")
	if len(f.Steps) == 0 || len(f.Links) != 1 || f.Links[0].URL != "https://ads.google.com/aw/assetreport/associations?campaignId=7&__e=2018958413" {
		t.Fatalf("lead form terms: %+v", f)
	}
	if !strings.Contains(f.Error, "201-895-8413") || strings.Contains(f.Error, "LEAD_FORM") || !strings.Contains(strings.Join(f.Steps, " "), "press Save") {
		t.Errorf("lead form terms in plain words: %+v", f)
	}
}

func TestLeadPageBusinessProfileAndOneRecordPerKey(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	tn := db.Tenant.Create().SetID(tid).SetName("Profile Test").SetSlug("bp-" + tid.String()[:8]).SetBusinessType("saas").SaveX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SaveX(ctx)
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyLeadPageURL).SetConfigValue("https://app.example/book/cvx").ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	f := &fake{reads: autoReads(), write: autoWrite, fail: map[string]string{"assetGroups:mutate": profileRefusal}}
	srv := f.server(t)
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Now: func() time.Time { return clock }}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	g := google.AssetGroup{ID: "44", Name: "Main", CampaignID: "7", CampaignName: "Software"}

	if err := o.leadPageFor(ctx, ads, a, g, []string{"https://codevertex.example/"}, "https://app.example/book/cvx", true, false); err != nil {
		t.Fatalf("a business profile refusal is a manual step, not an error: %v", err)
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindLeadPage)).AllX(ctx)
	if len(rows) != 1 || changeOf(rows[0]).Status != ChangeManual || changeOf(rows[0]).AssetGroupID != "44" {
		t.Fatalf("lead page rows: %+v", rows)
	}
	for _, w := range f.writes {
		if strings.Contains(w, "FINAL_URL_EXPANSION") {
			t.Fatal("expansion turned off although the lead page was not set")
		}
	}
	// Never again: not on the next run, not on an owner-approved run naming the page.
	n := len(f.writes)
	_ = o.leadPageFor(ctx, ads, a, g, []string{"https://codevertex.example/"}, "https://app.example/book/cvx", true, false)
	_ = o.leadPageFor(ctx, ads, a, g, nil, "https://app.example/book/other", true, true)
	for _, w := range f.writes[n:] {
		if strings.Contains(w, "assetGroups:mutate") {
			t.Fatalf("the refused write was sent again: %s", w)
		}
	}

	// A change that fails, fails again, then succeeds stays one record with its attempts.
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyExclusions).SetConfigValue("app:60002").ExecX(ctx)
	f.fail = map[string]string{"customerNegativeCriteria:mutate": `{"error":{"code":400,"message":"bad category"}}`}
	_ = o.exclusions(ctx, ads, a, true)
	clock = clock.Add(time.Hour)
	_ = o.exclusions(ctx, ads, a, true)
	f.fail = nil
	clock = clock.Add(time.Hour)
	if err := o.exclusions(ctx, ads, a, true); err != nil {
		t.Fatal(err)
	}
	ex := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("key", KindExclusions+":app:60002")).AllX(ctx)
	if len(ex) != 1 {
		t.Fatalf("want one exclusions record, got %d", len(ex))
	}
	c := changeOf(ex[0])
	if c.Status != ChangeApplied || !c.CanUndo || len(c.Attempts) != 2 || !strings.Contains(c.Attempts[0].Error, "bad category") ||
		c.LastAt == nil || !c.LastAt.Equal(clock) {
		t.Fatalf("exclusions record: %+v", c)
	}
	_ = tn
}
