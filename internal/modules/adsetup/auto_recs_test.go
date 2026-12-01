package adsetup

import (
	"context"
	"errors"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
)

// recTenant is a Kenyan business with one USD Google Ads account and a phone number.
func recTenant(t *testing.T, db *ent.Client, ctx context.Context, meta map[string]any) (*ent.Tenant, *ent.ConnectedAccount) {
	t.Helper()
	tid := uuid.New()
	tn := db.Tenant.Create().SetID(tid).SetName("Rec Test").SetSlug("rec-" + tid.String()[:8]).SetBusinessType("saas").SetCountry("KE").
		SetMetadata(meta).SaveX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SetMetadata(map[string]any{"currency": "USD"}).SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	return tn, a
}

func recReads() map[string]string {
	return map[string]string{
		"recommendation": `{"results":[` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/1","type":"SITELINK_ASSET","campaign":"customers/1/campaigns/7"}},` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/2","type":"RESPONSIVE_SEARCH_AD_ASSET","campaign":"customers/1/campaigns/7",` +
			`"responsiveSearchAdAssetRecommendation":{"currentAd":{"id":"55"}}}},` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/3","type":"OPTIMIZE_AD_ROTATION","campaign":"customers/1/campaigns/7","adGroup":"customers/1/adGroups/77"}},` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/4","type":"CALL_ASSET","campaign":"customers/1/campaigns/7"}},` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/5","type":"CAMPAIGN_BUDGET","campaign":"customers/1/campaigns/7","campaignBudget":"customers/1/campaignBudgets/3",` +
			`"impact":{"baseMetrics":{"clicks":100,"conversions":2,"costMicros":"70000000"},"potentialMetrics":{"clicks":150,"conversions":3,"costMicros":"105000000"}},` +
			`"campaignBudgetRecommendation":{"currentBudgetAmountMicros":"8000000","recommendedBudgetAmountMicros":"15000000"}}},` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/6","type":"TEXT_AD","campaign":"customers/1/campaigns/7"}},` +
			`{"recommendation":{"resourceName":"customers/1/recommendations/7","type":"MAXIMIZE_CLICKS_OPT_IN","campaign":"customers/1/campaigns/7"}}]}`,
		"campaign_asset": `{}`,
		"customer_asset": `{}`,
		"ad_group_ad":    `{"results":[{"adGroupAd":{"ad":{"id":"55","responsiveSearchAd":{"headlines":[{"text":"Old one"},{"text":"Old two"}],"descriptions":[{"text":"Old desc"}]}}}}]}`,
		"ad_group":       `{"results":[{"adGroup":{"id":"77","adRotationMode":"ROTATE_FOREVER"}}]}`,
	}
}

func recOptimiser(db *ent.Client) *AutoOptimiser {
	h := &Handler{DB: db, Logger: zap.NewNop(),
		Facts: func(context.Context, uuid.UUID) (marketingos.BusinessFacts, error) {
			return marketingos.BusinessFacts{Phone: "0712 345 678"}, nil
		}}
	return &AutoOptimiser{H: h, Logger: zap.NewNop()}
}

func recRows(t *testing.T, db *ent.Client, tid uuid.UUID) map[string]Change {
	t.Helper()
	out := map[string]Change{}
	for _, r := range db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).AllX(context.Background()) {
		c := changeOf(r)
		out[c.RecType] = c
	}
	return out
}

func TestNoSpendRecommendationsApplyWithUndo(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tn, a := recTenant(t, db, ctx, map[string]any{})
	f := &fake{reads: recReads(), write: `{"results":[{"resourceName":"x"}]}`}
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o := recOptimiser(db)
	if err := o.recommendations(ctx, ads, a, tn); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(f.writes, "\n")
	for _, want := range []string{"recommendations/1\"", "recommendations/2\"", "recommendations/3\"",
		`"callAsset":{"adAssetApplyParameters":{"newAssets":[{"callAsset":{"countryCode":"KE","phoneNumber":"+254712345678"}}],"scope":"CAMPAIGN"}}`} {
		if !strings.Contains(all, want) {
			t.Errorf("not applied: %s\n%s", want, all)
		}
	}
	for _, never := range []string{"recommendations/5\"", "recommendations/6\"", "recommendations/7\""} {
		if strings.Contains(all, never) {
			t.Errorf("applied without the owner: %s", never)
		}
	}
	rows := recRows(t, db, tn.ID)
	if c := rows["RESPONSIVE_SEARCH_AD_ASSET"]; c.Status != ChangeApplied || !c.CanUndo || c.Kind != KindRecAssets {
		t.Fatalf("rsa %+v", c)
	}
	if c := rows["OPTIMIZE_AD_ROTATION"]; c.Status != ChangeApplied || c.Undo["rotation"] != "ROTATE_FOREVER" {
		t.Fatalf("rotation %+v", c)
	}
	if c := rows["CAMPAIGN_BUDGET"]; c.Status != ChangePending || !c.Spend || c.Impact == nil || c.Impact.RecommendedBudget != 15 ||
		!strings.Contains(strings.Join(c.Points, " "), "Google estimates +50 clicks and +1.0 conversions, cost +USD 35.00") {
		t.Fatalf("budget %+v %v", c, c.Points)
	}
	if c := rows["TEXT_AD"]; c.Status != ChangeManual || c.Spend {
		t.Fatalf("text ad %+v", c)
	}
	if c := rows["MAXIMIZE_CLICKS_OPT_IN"]; c.Status != ChangePending || !c.Spend {
		t.Fatalf("bidding %+v", c)
	}

	// Undo of the search ad writes its old texts back; of the rotation, the old mode.
	n := len(f.writes)
	if _, err := ApplyAction(ctx, ads, "1", rows["RESPONSIVE_SEARCH_AD_ASSET"], "undo", nil); err != nil {
		t.Fatal(err)
	}
	if w := f.writes[n]; !strings.Contains(w, "/customers/1/ads:mutate") || !strings.Contains(w, `"headlines":[{"text":"Old one"},{"text":"Old two"}]`) {
		t.Fatalf("undo %s", w)
	}
	if _, err := ApplyAction(ctx, ads, "1", rows["OPTIMIZE_AD_ROTATION"], "undo", nil); err != nil ||
		!strings.Contains(f.writes[n+1], `"adRotationMode":"ROTATE_FOREVER"`) {
		t.Fatalf("rotation undo %v %s", err, f.writes[n+1])
	}

	// A second run sends nothing again.
	n = len(f.writes)
	_ = o.recommendations(ctx, ads, a, tn)
	if extra := f.writes[n:]; len(extra) != 0 {
		t.Fatalf("second run wrote %v", extra)
	}
}

func TestApproveFirstModeAndBudgetHeldAtTheCap(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	// Run ads: USD 70 over 7 days, so at most USD 10 a day.
	tn, a := recTenant(t, db, ctx, map[string]any{"run_ads": map[string]any{"total_cap": 70, "days": 7, "amounts_currency": "USD"}})
	db.ServiceConfig.Create().SetTenantID(tn.ID).SetConfigKey(KeyRecMode).SetConfigValue("approve").ExecX(ctx)
	f := &fake{reads: recReads(), write: `{"results":[{"resourceName":"x"}]}`}
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o := recOptimiser(db)
	if err := o.recommendations(ctx, ads, a, tn); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("approve-first applied %v", f.writes)
	}
	rows := recRows(t, db, tn.ID)
	rot := rows["OPTIMIZE_AD_ROTATION"]
	if rot.Status != ChangePending || rot.Spend {
		t.Fatalf("rotation card %+v", rot)
	}
	c, err := o.ApproveRec(ctx, ads, a, rot)
	if err != nil || c.Status != ChangeApplied || !canUndoRec(c.Undo) {
		t.Fatalf("approve %v %+v", err, c)
	}

	b := rows["CAMPAIGN_BUDGET"]
	c, err = o.ApproveRec(ctx, ads, a, b)
	if err != nil || c.Status != ChangeApplied {
		t.Fatalf("budget %v %+v", err, c)
	}
	if w := f.writes[len(f.writes)-1]; !strings.Contains(w, `"campaignBudget":{"newBudgetAmountMicros":"10000000"}`) {
		t.Fatalf("not held at the cap: %s", w)
	}
	if _, err := ApplyAction(ctx, ads, "1", c, "undo", nil); err != nil ||
		!strings.Contains(f.writes[len(f.writes)-1], `"amountMicros":"8000000"`) {
		t.Fatalf("budget undo %v %s", err, f.writes[len(f.writes)-1])
	}

	// Already at the cap: refused, nothing sent.
	b.Undo["current_micros"] = "10000000"
	n := len(f.writes)
	_, err = o.ApproveRec(ctx, ads, a, b)
	var ce *CapError
	if !errors.As(err, &ce) || len(f.writes) != n {
		t.Fatalf("over the cap: %v", err)
	}

	// No cap: Google's amount.
	tn.Update().SetMetadata(map[string]any{}).ExecX(ctx)
	b.Undo["current_micros"] = "8000000"
	if _, err := o.ApproveRec(ctx, ads, a, b); err != nil || !strings.Contains(f.writes[len(f.writes)-1], `"newBudgetAmountMicros":"15000000"`) {
		t.Fatalf("no cap %v %s", err, f.writes[len(f.writes)-1])
	}
}

func TestImpactLinesAndSpendClasses(t *testing.T) {
	if !changesSpend("CAMPAIGN_BUDGET") || !changesSpend("SOMETHING_NEW") || changesSpend("CALLOUT_ASSET") || changesSpend("TEXT_AD") ||
		changesSpend("OPTIMIZE_AD_ROTATION") || !changesSpend("RAISE_BUDGET_PERFORMANCE_TOO_LOW") {
		t.Fatal("spend classes")
	}
	l := ImpactLines(&Impact{Currency: "USD", CurrentBudget: 8, RecommendedBudget: 15, CapBudget: 10})
	if len(l) != 1 || l[0] != "Daily budget USD 8.00 to USD 15.00 (MarketFlow sets at most USD 10.00, your Run ads cap)" {
		t.Fatalf("%v", l)
	}
}
