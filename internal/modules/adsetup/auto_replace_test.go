package adsetup

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

func TestReplacementAssetGroupApproveFollowUndo(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Replace Test").SetSlug("rp-" + tid.String()[:8]).SetBusinessType("saas").ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	f := &fake{
		reads: map[string]string{
			"asset_group_asset":  `{"results":[{"assetGroupAsset":{"asset":"customers/1/assets/11","fieldType":"HEADLINE"}},{"assetGroupAsset":{"asset":"customers/1/assets/12","fieldType":"MARKETING_IMAGE"}}]}`,
			"asset_group_signal": `{"results":[{"assetGroupSignal":{"searchTheme":{"text":"school software"}}}]}`,
			"asset_group":        `{"results":[{"assetGroup":{"id":"88","primaryStatus":"PENDING"}}]}`,
		},
		write: `{"results":[{"resourceName":"customers/1/assetGroups/44"}],"mutateOperationResponses":[{"assetGroupResult":{"resourceName":"customers/1/assetGroups/88"}}]}`,
		fail:  map[string]string{"assetGroups:mutate": profileRefusal},
	}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Portal: "https://app.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	g := google.AssetGroup{ID: "44", Name: "Asset Group 1", CampaignID: "7", CampaignName: "Software"}

	// The Business Profile refusal makes the manual step.
	_ = o.leadPageFor(ctx, ads, a, g, []string{"https://codevertex.example/"}, "https://app.example/f/offer", true, false)
	row := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindLeadPage)).OnlyX(ctx)
	c := changeOf(row)
	guide(&c, "1")
	if c.Status != ChangeManual || c.ApproveLabel == "" {
		t.Fatalf("manual step: %+v", c)
	}

	// Approve: Google refuses the new group, the step stays manual with the reason and the try.
	f.fail = map[string]string{"googleAds:mutate": `{"error":{"code":400,"message":"Asset group is missing required assets"}}`}
	got, err := o.ReplaceGroup(ctx, ads, a, changeOf(row))
	if err != nil || got.Status != ChangeManual || !strings.HasPrefix(got.Error, replaceRefused) || len(got.Attempts) != 1 {
		t.Fatalf("refused: %+v %v", got, err)
	}

	// Approve again: the new group is made in one call with the lead page, the assets and signals.
	f.fail = nil
	n := len(f.writes)
	got, err = o.ReplaceGroup(ctx, ads, a, changeOf(row))
	if err != nil || got.Status != ChangeApplied || got.Undo["new_group"] != "customers/1/assetGroups/88" {
		t.Fatalf("approved: %+v %v", got, err)
	}
	if len(f.writes) != n+1 || !strings.HasSuffix(strings.Fields(f.writes[n])[0], "/customers/1/googleAds:mutate") {
		t.Fatalf("writes %v", f.writes[n:])
	}
	var body struct {
		Ops []map[string]map[string]map[string]any `json:"mutateOperations"`
	}
	_ = json.Unmarshal([]byte(strings.SplitN(f.writes[n], " ", 2)[1]), &body)
	grp := body.Ops[0]["assetGroupOperation"]["create"]
	if grp["finalUrls"].([]any)[0] != "https://app.example/f/offer" || grp["campaign"] != "customers/1/campaigns/7" || grp["name"] != "Asset Group 1 (lead page)" || len(body.Ops) != 4 {
		t.Fatalf("new group body: %v", body.Ops)
	}
	row.Update().SetPayload(got.payload()).ExecX(ctx)

	// Follow-up: not Eligible yet, nothing paused; Eligible, the old group is paused once.
	n = len(f.writes)
	if err := o.followReplacements(ctx, ads, a); err != nil || len(f.writes) != n {
		t.Fatalf("paused too early: %v %v", err, f.writes[n:])
	}
	f.reads["asset_group"] = `{"results":[{"assetGroup":{"id":"88","primaryStatus":"ELIGIBLE"}}]}`
	_ = o.followReplacements(ctx, ads, a)
	_ = o.followReplacements(ctx, ads, a)
	if len(f.writes) != n+1 || !strings.Contains(f.writes[n], `"status":"PAUSED"`) || !strings.Contains(f.writes[n], "assetGroups/44") {
		t.Fatalf("pause writes: %v", f.writes[n:])
	}
	c = changeOf(db.AuditLog.GetX(ctx, row.ID))
	if c.Undo["old_paused"] != true || c.Undo["checks"] != float64(2) || !c.CanUndo {
		t.Fatalf("after pause: %+v", c)
	}
	// The old group's final URL is never written again.
	n = len(f.writes)
	_ = o.leadPageFor(ctx, ads, a, g, nil, "https://app.example/f/other", true, true)
	for _, w := range f.writes[n:] {
		if strings.Contains(w, "finalUrls") && strings.Contains(w, "assetGroups/44") {
			t.Fatalf("old group written: %s", w)
		}
	}

	// Undo: the old group is enabled again and the new one removed.
	n = len(f.writes)
	u, err := ApplyAction(ctx, ads, a.ExternalID, c, "undo", nil)
	if err != nil || u.Status != ChangeUndone || len(f.writes) != n+2 ||
		!strings.Contains(f.writes[n], `"status":"ENABLED"`) || !strings.Contains(f.writes[n+1], `"remove":"customers/1/assetGroups/88"`) {
		t.Fatalf("undo: %+v %v %v", u, err, f.writes[n:])
	}
}

func TestReplacementGivesUpAfterBoundedChecks(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Give Up").SetSlug("gu-" + tid.String()[:8]).SetBusinessType("saas").ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	f := &fake{reads: map[string]string{"asset_group": `{"results":[{"assetGroup":{"id":"88","primaryStatus":"NOT_ELIGIBLE"}}]}`}, write: `{}`}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Now: func() time.Time { return time.Now() }}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	o.log(ctx, a, Change{Kind: KindLeadPage, Key: KindLeadPage + ":44", CampaignID: "7", Status: ChangeApplied, Title: "New asset group",
		Undo: map[string]any{"new_group": "customers/1/assetGroups/88", "old_group": "44", "checks": maxReplaceChecks - 1}})
	for range 3 {
		_ = o.followReplacements(ctx, ads, a)
	}
	c := changeOf(db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid)).OnlyX(ctx))
	if c.Undo["gave_up"] != true || c.Undo["checks"] != float64(maxReplaceChecks) || len(f.writes) != 0 ||
		!strings.Contains(strings.Join(c.Points, " "), "Pause the old asset group yourself") {
		t.Fatalf("gave up: %+v writes %v", c, f.writes)
	}
}
