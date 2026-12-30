package adsetup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

func TestGroupChangesFoldsVariantsOfOneIssue(t *testing.T) {
	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rows := []Change{
		{ID: "new", At: t0.Add(2 * time.Hour), Kind: KindExclusions, Key: KindExclusions + ":app:all", Status: ChangeApplied, Points: []string{"Every mobile app (all app categories)"}},
		{ID: "old", At: t0, Kind: KindExclusions, Key: KindExclusions + ":app:69500", Status: ChangeDismissed, Error: "INVALID_MOBILE_APP_CATEGORY", Points: []string{"Every mobile app"}},
		{ID: "lp1", At: t0, Kind: KindLeadPage, Key: KindLeadPage + ":44", CampaignID: "7", Status: ChangeFailed, Error: "x"},
		{ID: "lp2", At: t0.Add(time.Hour), Kind: KindLeadPage, Key: KindLeadPage + ":44:https://a.example", CampaignID: "7", Status: ChangeManual},
		{ID: "lp3", At: t0, Kind: KindLeadPage, Key: KindLeadPage + ":45", CampaignID: "7", Status: ChangeFailed},
		{ID: "r1", At: t0, Kind: KindRecommendation, Key: KindRecommendation + ":customers/1/recommendations/1", Status: ChangePending},
		{ID: "r2", At: t0, Kind: KindRecommendation, Key: KindRecommendation + ":customers/1/recommendations/2", Status: ChangePending},
	}
	got := groupChanges(rows)
	ids := map[string]Change{}
	for _, c := range got {
		ids[c.ID] = c
	}
	if len(got) != 5 || ids["old"].ID != "" || ids["lp1"].ID != "" {
		t.Fatalf("records: %v", got)
	}
	if ex := ids["new"]; len(ex.Attempts) != 1 || ex.Attempts[0].Status != ChangeDismissed || ex.Attempts[0].Error != "INVALID_MOBILE_APP_CATEGORY" || ex.Group != KindExclusions {
		t.Fatalf("exclusions: %+v", ex)
	}
	if lp := ids["lp2"]; len(lp.Attempts) != 1 || lp.Group != KindLeadPage+":7:44" {
		t.Fatalf("lead page: %+v", lp)
	}
}

// recheckSetup is a tenant and Google Ads account with the asset, automation and recommendation
// passes off, so a pass is the lead-ready fixes only.
func recheckSetup(t *testing.T) (*ent.Client, *ent.ConnectedAccount, uuid.UUID) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Recheck").SetSlug("rc-" + tid.String()[:8]).SetBusinessType("saas").ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SetMetadata(map[string]any{metaLeadFormPrivacy: "https://biz.example/privacy"}).SaveX(ctx)
	for k, v := range map[string]string{KeyAutoAssets: "off", KeyAutoAutomation: "off", KeyAutoRecommend: "off", KeyExclusions: "app:60002"} {
		db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(k).SetConfigValue(v).ExecX(ctx)
	}
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	return db, a, tid
}

func recheckReads() map[string]string {
	r := autoReads()
	r["asset_group"] = `{"results":[{"assetGroup":{"id":"44","name":"Main","status":"ENABLED","finalUrls":["https://lead.example/f/x"]},"campaign":{"id":"7","name":"Software","status":"ENABLED"}},` +
		`{"assetGroup":{"id":"55","name":"Profile group","status":"ENABLED"},"campaign":{"id":"7","name":"Software","status":"ENABLED"}}]}`
	return r
}

// Google's lead form terms wait on the owner: the refusal does not fail the account's run (which
// would hold back every other fix for days), and the form is tried again on the next run.
func TestLeadFormTermsDoNotHoldTheAccountBack(t *testing.T) {
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	f := &fake{reads: recheckReads(), fail: map[string]string{"googleAds:mutate": `{"error":{"message":"x","details":[{"errors":[{"errorCode":{"assetError":"LEAD_FORM_MISSING_AGREEMENT"}}]}]}}`}}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), WebhookBase: "https://api.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	tn := db.Tenant.GetX(ctx, tid)
	for run := 1; run <= 2; run++ {
		if err := o.leadForm(ctx, ads, a, tn, google.AssetGroup{CampaignID: "7", CampaignName: "Software"}, ""); err != nil || len(f.writes) != run {
			t.Fatalf("run %d: %v, %d writes", run, err, len(f.writes))
		}
	}
	c := changeOf(db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).OnlyX(ctx))
	if c.Status != ChangeFailed || !leadFormTermsRefusal(c.Error) || len(c.Attempts) != 1 {
		t.Fatalf("record %+v", c)
	}
	// A wait caused by a query of our own that Google refused is lifted; any other wait is kept.
	for e, want := range map[string]bool{"google ads 400: x (UNRECOGNIZED_FIELD)": false, "google ads 403: no access": true} {
		row := &ent.ConnectedAccount{Metadata: map[string]any{autoMeta: map[string]any{"error": e, "next_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}}
		if got := o.backingOff(row); got != want {
			t.Errorf("%s: waits %v", e, got)
		}
	}
}

// While Google says the terms are not accepted the daily run sends nothing; the owner's Try again
// does. A form made by hand to accept them does not stand in for MarketFlow's own.
func TestLeadFormWaitsForTheTermsAndReplacesAHandMadeForm(t *testing.T) {
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	f := &fake{reads: recheckReads(), write: autoWrite}
	terms := func(s string) {
		f.reads["customer"] = `{"results":[{"customer":{"id":"1","customerAgreementSetting":` + s + `}}]}`
	}
	terms(`{}`)
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), WebhookBase: "https://api.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	tn := db.Tenant.GetX(ctx, tid)
	group := google.AssetGroup{CampaignID: "7", CampaignName: "Software"}
	run := func(ctx context.Context) Change {
		t.Helper()
		if err := o.leadForm(ctx, ads, a, tn, group, ""); err != nil {
			t.Fatal(err)
		}
		return changeOf(db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).OnlyX(ctx))
	}
	if c := run(ctx); c.Status != ChangeFailed || !leadFormTermsRefusal(c.Error) || len(f.writes) != 0 {
		t.Fatalf("terms not accepted: %+v, writes %v", c, f.writes)
	}

	// Accepted by saving a form by hand, and Google refuses a second one: the owner is told to
	// remove the first.
	terms(`{"acceptedLeadFormTerms":true}`)
	hand := `{"results":[{"campaignAsset":{"fieldType":"LEAD_FORM"},"asset":{"id":"9","leadFormAsset":{%s}}}]}`
	f.reads["campaign_asset"] = fmt.Sprintf(hand, "")
	f.fail = map[string]string{"googleAds:mutate": `{"error":{"message":"x","details":[{"errors":[{"errorCode":{"resourceCountLimitExceededError":"RESOURCE_LIMIT"}}]}]}}`}
	c := run(ctx)
	if c.Status != ChangeFailed || !strings.HasPrefix(c.Error, secondFormRefused) || len(f.writes) != 1 {
		t.Fatalf("form by hand: %+v, writes %v", c, f.writes)
	}
	guide(&c, "9918432533")
	if strings.Contains(c.Error, secondFormRefused) || !strings.Contains(strings.Join(c.Steps, " "), "remove the lead form you made by hand") {
		t.Fatalf("steps %+v", c)
	}

	// MarketFlow's own form is there: done, nothing is sent.
	f.reads["campaign_asset"] = fmt.Sprintf(hand, `"deliveryMethods":[{"webhook":{"advertiserWebhookUrl":"https://api.example/api/v1/public/google-lead-form/`+a.ID.String()+`"}}]`)
	if c := run(WithOwnerRetry(ctx)); c.Status != ChangeResolved || len(f.writes) != 1 {
		t.Fatalf("own form: %+v, writes %v", c, f.writes)
	}
}

func TestTryAgainLeadFormIgnoresTheWeeklyWait(t *testing.T) {
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	f := &fake{reads: recheckReads(), write: autoWrite}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), WebhookBase: "https://api.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	tn := db.Tenant.GetX(ctx, tid)
	o.log(ctx, a, Change{Kind: KindLeadForm, Key: KindLeadForm + ":7", CampaignID: "7", CampaignName: "Software", Status: ChangeFailed,
		Title: "Added a Google lead form", Error: "google ads 400: x (POLICY_FINDING)"})

	// The scheduled pass keeps the weekly wait: nothing is sent.
	if err := o.leadForm(ctx, ads, a, tn, google.AssetGroup{CampaignID: "7", CampaignName: "Software"}, ""); err != nil || len(f.writes) != 0 {
		t.Fatalf("scheduled run wrote: %v %v", err, f.writes)
	}
	// An approved run (owner retry) does try it again.
	if !o.settled(ctx, a, KindLeadForm+":7") || o.settled(WithOwnerRetry(ctx), a, KindLeadForm+":7") {
		t.Fatal("owner retry must lift the weekly wait")
	}
	row := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).OnlyX(ctx)
	c, err := o.retryOne(ctx, ads, a, row)
	if err != nil || c.Status != ChangeApplied || len(c.Attempts) != 1 || !strings.Contains(c.Attempts[0].Error, "POLICY_FINDING") {
		t.Fatalf("retry: %+v %v", c, err)
	}
	if all := strings.Join(f.writes, "\n"); !strings.Contains(all, `"leadFormAsset"`) || !strings.Contains(all, `"privacyPolicyUrl":"https://biz.example/privacy"`) {
		t.Fatalf("writes %v", f.writes)
	}
	if n := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).CountX(ctx); n != 1 {
		t.Fatalf("one record, got %d rows", n)
	}
	if _, err := o.retryOne(ctx, ads, a, db.AuditLog.GetX(ctx, row.ID)); err != errNotNow {
		t.Fatalf("an applied change was tried again: %v", err)
	}
	f2 := Change{Kind: KindLeadForm, CampaignID: "7", Status: ChangeFailed, Error: "LEAD_FORM_MISSING_AGREEMENT"}
	guide(&f2, "1")
	if !strings.Contains(strings.Join(f2.Steps, " "), "press Try again") {
		t.Fatalf("steps %v", f2.Steps)
	}
}

// 30 December 2026: the total limit had paused the campaign, the reads name running campaigns only,
// and the owner's Try again answered "nothing to send". Try again now works on the paused campaign;
// Check now, which covers the whole account, says that the campaign is paused.
func TestTryAgainWorksOnAPausedCampaign(t *testing.T) {
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	f := &fake{reads: recheckReads(), write: autoWrite}
	f.reads["campaign"] = strings.Replace(f.reads["campaign"], `"status":"ENABLED"`, `"status":"PAUSED"`, 1)
	srv := f.server(t)
	answer := srv.Config.Handler
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "campaign.status = 'ENABLED'") {
			_, _ = io.WriteString(w, `{}`) // no campaign runs
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		answer.ServeHTTP(w, r)
	})
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), WebhookBase: "https://api.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o.log(ctx, a, Change{Kind: KindAutomation, Key: KindAutomation + ":7", CampaignID: "7", CampaignName: "Software", Status: ChangeFailed,
		Title: "Turned on Google's automatic assets in \"Software\"", Error: "google ads 400: x (INTERNAL_ERROR)"})
	record := func() *ent.AuditLog {
		return db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindAutomation)).OnlyX(ctx)
	}

	_ = o.checkNow(ctx, ads, a)
	if c := changeOf(record()); c.Status != ChangeFailed || len(c.Attempts) == 0 || !strings.Contains(c.Attempts[len(c.Attempts)-1].Error, "this campaign is paused") {
		t.Fatalf("check now: %+v", c)
	}
	before := len(f.writes)
	c, err := o.retryOne(ctx, ads, a, record())
	if err != nil || c.Status != ChangeApplied {
		t.Fatalf("try again: %+v %v", c, err)
	}
	if sent := strings.Join(f.writes[before:], "\n"); !strings.Contains(sent, `"assetAutomationType":"TEXT_ASSET_AUTOMATION"`) || strings.Contains(sent, `"status":"ENABLED"`) {
		t.Fatalf("the change goes out and the campaign stays paused: %s", sent)
	}
}

// An asset group with no final URL sends its clicks to the Business Profile: the owner is told once,
// with the steps and the approval, and nothing is written to Google.
func TestGroupWithoutAPageIsShownToTheOwnerOnce(t *testing.T) {
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyLeadPageURL).SetConfigValue("https://app.example/p/shop").ExecX(ctx)
	f := &fake{reads: recheckReads(), write: autoWrite}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), WebhookBase: "https://api.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	tn := db.Tenant.GetX(ctx, tid)
	for run := 1; run <= 2; run++ {
		_ = o.leadReady(ctx, ads, a, tn, LeadReadyOptions{})
	}
	c := changeOf(db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindLeadPage)).OnlyX(ctx))
	if c.Status != ChangeManual || c.AssetGroupID != "55" || newPage(c) != "https://app.example/p/shop" {
		t.Fatalf("step: %+v", c)
	}
	guide(&c, "1")
	if c.ApproveLabel != replaceLabel || len(c.Steps) == 0 || !strings.Contains(c.Error, "Business Profile") {
		t.Fatalf("shown: %+v", c)
	}
	for _, w := range f.writes {
		if strings.Contains(w, "assetGroups:mutate") {
			t.Fatalf("written: %s", w)
		}
	}
}

func TestCheckNowRetriesRefusedAndRereadsManualSteps(t *testing.T) {
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	f := &fake{reads: recheckReads(), write: autoWrite}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), WebhookBase: "https://api.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o.log(ctx, a, Change{Kind: KindExclusions, Key: KindExclusions + ":app:60002", Status: ChangeFailed, Error: "timeout"})
	o.log(ctx, a, Change{Kind: KindLeadPage, Key: KindLeadPage + ":55", AssetGroupID: "55", CampaignID: "7", Status: ChangeManual,
		Title: "Send the clicks of \"Profile group\" to your lead page", Error: "VALUE_MUST_BE_UNSET"})
	o.log(ctx, a, Change{Kind: KindAutomation, Key: KindAutomation + ":9", CampaignID: "9", Status: ChangeDismissed})

	// The scheduled run keeps the wait: the refused exclusion is not sent.
	_ = o.runGoogle(ctx, ads, a)
	for _, w := range f.writes {
		if strings.Contains(w, "customerNegativeCriteria") {
			t.Fatal("the scheduled run retried within the week")
		}
	}
	if err := o.checkNow(ctx, ads, a); err != nil {
		t.Fatal(err)
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).AllX(ctx)
	by := map[string]Change{}
	for _, r := range rows {
		c := changeOf(r)
		by[c.Kind] = c
	}
	if ex := by[KindExclusions]; ex.Status != ChangeApplied || len(ex.Attempts) != 1 || ex.LastAt == nil {
		t.Fatalf("exclusion: %+v", ex)
	}
	lp := by[KindLeadPage]
	if lp.Status != ChangeManual || len(lp.Attempts) == 0 || !strings.Contains(lp.Attempts[0].Error, "still sends its clicks") {
		t.Fatalf("manual step: %+v", lp)
	}
	if by[KindAutomation].Status != ChangeDismissed || len(by[KindAutomation].Attempts) != 0 {
		t.Fatalf("a dismissed change was touched: %+v", by[KindAutomation])
	}
	for _, w := range f.writes {
		if strings.Contains(w, "assetGroups:mutate") {
			t.Fatalf("the Business Profile group was written: %s", w)
		}
	}
	if s, _ := db.ConnectedAccount.GetX(ctx, a.ID).Metadata[metaLastCheck].(string); s == "" {
		t.Fatal("last check not kept")
	}

	// The owner fixed the group in Google Ads: the next check marks the step done.
	f.reads["asset_group"] = strings.Replace(f.reads["asset_group"], `"name":"Profile group","status":"ENABLED"`, `"name":"Profile group","status":"PAUSED"`, 1)
	_ = o.checkNow(ctx, ads, a)
	lpRow := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindLeadPage)).OnlyX(ctx)
	if c := changeOf(lpRow); c.Status != ChangeResolved {
		t.Fatalf("not resolved: %+v", c)
	}
}

func TestDeleteIssueKeepsWhatCanBeUndone(t *testing.T) {
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop()}
	o.log(ctx, a, Change{Kind: KindExclusions, Key: KindExclusions + ":app:69500", Status: ChangeDismissed})
	o.log(ctx, a, Change{Kind: KindExclusions, Key: KindExclusions + ":app:all", Status: ChangeApplied, Undo: map[string]any{"criteria": []string{"x"}}})
	o.log(ctx, a, Change{Kind: KindExclusions, Key: KindExclusions + ":app:60002", Status: ChangeFailed})
	o.log(ctx, a, Change{Kind: KindLeadForm, Key: KindLeadForm + ":7", CampaignID: "7", Status: ChangeFailed})
	applied := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("key", KindExclusions+":app:all")).OnlyX(ctx)
	if _, err := DeleteIssue(ctx, db, a, changeOf(applied)); err != errNotNow {
		t.Fatalf("an undoable change was deleted: %v", err)
	}
	failed := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("key", KindExclusions+":app:60002")).OnlyX(ctx)
	n, err := DeleteIssue(ctx, db, a, changeOf(failed))
	if err != nil || n != 2 {
		t.Fatalf("deleted %d %v", n, err)
	}
	left := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).AllX(ctx)
	if len(left) != 2 {
		t.Fatalf("left %d rows", len(left))
	}
	for _, r := range left {
		if k := changeOf(r).Key; k != KindExclusions+":app:all" && k != KindLeadForm+":7" {
			t.Fatalf("unexpected row left: %s", k)
		}
	}
}
