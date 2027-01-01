package adsetup

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

const autoTestDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

func autoDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", autoTestDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// autoReads is one running Performance Max campaign (120 clicks, no conversion) with a poor asset
// group on the website's home page, text automation opted out and two recommendations.
func autoReads() map[string]string {
	return map[string]string{
		"asset_group":       `{"results":[{"assetGroup":{"id":"44","name":"Main","adStrength":"POOR","finalUrls":["https://codevertex.example/"]},"campaign":{"id":"7","name":"Software"}}]}`,
		"asset_group_asset": `{"results":[{"assetGroup":{"id":"44"},"assetGroupAsset":{"fieldType":"HEADLINE"},"asset":{"textAsset":{"text":"School fees system"}}}]}`,
		"campaign": `{"results":[{"campaign":{"id":"7","name":"Software","status":"ENABLED","assetAutomationSettings":[` +
			`{"assetAutomationType":"TEXT_ASSET_AUTOMATION","assetAutomationStatus":"OPTED_OUT"},` +
			`{"assetAutomationType":"FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION","assetAutomationStatus":"OPTED_IN"}]},` +
			`"metrics":{"clicks":"120","conversions":0}}]}`,
		"recommendation": `{"results":[{"recommendation":{"resourceName":"customers/1/recommendations/9","type":"CAMPAIGN_BUDGET","campaign":"customers/1/campaigns/7"}},` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/10","type":"SITELINK_ASSET","campaign":"customers/1/campaigns/7"}}]}`,
		"ad_group_ad":                  `{}`,
		"campaign_asset":               `{}`,
		"customer_asset":               `{}`,
		"customer_negative_criterion":  `{"results":[{"customerNegativeCriterion":{"mobileAppCategory":{"mobileAppCategoryConstant":"mobileAppCategoryConstants/60001"}}}]}`,
		"mobile_app_category_constant": `{"results":[{"mobileAppCategoryConstant":{"id":"60001"}},{"mobileAppCategoryConstant":{"id":"60002"}}]}`,
		"conversion_action":            `{"results":[{"conversionAction":{"resourceName":"customers/1/conversionActions/5","name":"MarketFlow lead","primaryForGoal":true}}]}`,
		"customer":                     `{"results":[{"customer":{"currencyCode":"KES"}}]}`,
		"asset_group_signal":           `{}`,
	}
}

const autoWrite = `{"results":[{"resourceName":"customers/1/conversionActions/77"}],` +
	`"mutateOperationResponses":[{"assetResult":{"resourceName":"customers/1/assets/3"}},{"assetGroupAssetResult":{"resourceName":"customers/1/assetGroupAssets/44~3~HEADLINE"}},` +
	`{"campaignAssetResult":{"resourceName":"customers/1/campaignAssets/7~8~LEAD_FORM"}}]}`

func TestAutoOptimiserFreeFixesUndoAndNoRepeat(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Codevertex Test").SetSlug("cvx-" + tid.String()[:8]).SetBusinessType("saas").
		SetMetadata(map[string]any{"privacy_url": "https://codevertex.example/privacy",
			"offerings": []any{map[string]any{"name": "School ERP", "description": "Fees, exams and reports in one place"}}}).ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SetMetadata(map[string]any{"conversion_actions": map[string]any{"Lead": "customers/1/conversionActions/5"}}).SaveX(ctx)
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyLeadPageURL).SetConfigValue("https://app.example/book/cvx").ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	f := &fake{reads: autoReads(), write: autoWrite}
	srv := f.server(t)
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Field string
			Form  map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if strings.HasPrefix(in.Field, "ad_") && in.Form["products"] != "School ERP: Fees, exams and reports in one place" {
			t.Errorf("%s: the writer has to read what each product is, got %q", in.Field, in.Form["products"])
		}
		items := map[string][]string{"ad_headline": {"Fees paid on time", "School fees system", "Reports in a click"},
			"ad_long_headline": {"One system for fees, exams and reports"}, "ad_description": {"Parents pay by M-Pesa and you see it at once.\u201d"}}[in.Field]
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}))
	defer ai.Close()
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, AIURL: ai.URL, AIKey: "k", HTTP: ai.Client(), Logger: zap.NewNop(), WebhookBase: "https://api.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}

	if err := o.runGoogle(ctx, ads, a); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(f.writes, "\n")
	for _, want := range []string{
		`"assetGroupAssetOperation"`, `"Fees paid on time"`, // headlines from the writer
		`"assetAutomationStatus":"OPTED_IN","assetAutomationType":"TEXT_ASSET_AUTOMATION"`, // text automation on
		`"finalUrls":["https://app.example/book/cvx"]`,                                     // 120 clicks, no conversion: the lead page
		`"assetAutomationStatus":"OPTED_OUT","assetAutomationType":"FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION"`,
		`"leadFormAsset"`, `"privacyPolicyUrl":"https://codevertex.example/privacy"`, `"advertiserWebhookUrl":"https://api.example/api/v1/public/google-lead-form/`,
		`"mobileAppCategoryConstant":"mobileAppCategoryConstants/60002"`, // every app category excluded
		`"name":"MarketFlow new lead"`, `"category":"SUBMIT_LEAD_FORM"`, `"name":"MarketFlow booked meeting"`,
		"/customers/1/recommendations:apply", // the free sitelink recommendation
	} {
		if !strings.Contains(all, want) {
			t.Errorf("no write with %s", want)
		}
	}
	if strings.Contains(all, "\u201d") {
		t.Error("a stray quote mark went to Google")
	}
	if strings.Contains(all, "recommendations/9") {
		t.Error("the budget recommendation was applied without approval")
	}
	if strings.Contains(all, `"PICTURE"`) || strings.Contains(all, `"imageAsset"`) {
		t.Error("a picture was added without the owner")
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).AllX(ctx)
	byKind := map[string][]Change{}
	for _, r := range rows {
		c := changeOf(r)
		byKind[c.Kind] = append(byKind[c.Kind], c)
	}
	if p := byKind[KindRecommendation]; len(p) != 1 || p[0].Status != ChangePending || !p[0].Spend {
		t.Fatalf("budget recommendation: %+v", p)
	}
	lp := byKind[KindLeadPage]
	if len(lp) != 1 || lp[0].Status != ChangeApplied || !lp[0].CanUndo {
		t.Fatalf("lead page: %+v", lp)
	}
	a = db.ConnectedAccount.GetX(ctx, a.ID)
	if m, _ := a.Metadata["conversion_actions"].(map[string]any); m["NewLead"] == nil || m["Booking"] == nil || m["Lead"] != "customers/1/conversionActions/5" {
		t.Fatalf("mapping %v", a.Metadata["conversion_actions"])
	}

	// A second run changes nothing: every key is settled.
	n := len(f.writes)
	if err := o.runGoogle(ctx, ads, a); err != nil {
		t.Fatal(err)
	}
	if extra := f.writes[n:]; len(extra) != 0 {
		t.Fatalf("second run wrote: %v", extra)
	}

	// Undo of the lead page puts the home page back, and it is never moved again.
	c, err := ApplyAction(ctx, ads, a.ExternalID, lp[0], "undo", nil)
	if err != nil || c.Status != ChangeUndone || !strings.Contains(f.writes[len(f.writes)-1], `"finalUrls":["https://codevertex.example/"]`) {
		t.Fatalf("undo: %v %+v %s", err, c, f.writes[len(f.writes)-1])
	}
	if _, err := ApplyAction(ctx, ads, a.ExternalID, c, "undo", nil); err == nil {
		t.Fatal("undone twice")
	}
	row := db.AuditLog.GetX(ctx, uuid.MustParse(lp[0].ID))
	row.Update().SetPayload(c.payload()).ExecX(ctx)
	n = len(f.writes)
	_ = o.runGoogle(ctx, ads, a)
	for _, w := range f.writes[n:] {
		if strings.Contains(w, "finalUrls") {
			t.Fatalf("an undone change came back: %s", w)
		}
	}
}

func TestParseExclusionsAndHomePage(t *testing.T) {
	if got := parseExclusions(""); len(got) != 1 || !got[0].AllApps {
		t.Fatalf("default %v", got)
	}
	if parseExclusions("off") != nil {
		t.Fatal("off")
	}
	got := parseExclusions("app:60000, placement:bad.example ,junk")
	if len(got) != 2 || got[1].List[0].Placement != "bad.example" || got[0].List[0].AppCategory != "60000" {
		t.Fatalf("%v", got)
	}
	if !homePage("https://a.example/") || !homePage("https://a.example") || homePage("https://a.example/book") {
		t.Fatal("home page")
	}
	if !changesSpend("CAMPAIGN_BUDGET") || !changesSpend("SOMETHING_NEW") || changesSpend("CALLOUT_ASSET") {
		t.Fatal("spend labels")
	}
}
