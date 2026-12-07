package adsetup

import (
	"context"
	"errors"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/googlevideos"
)

func TestCampaignLimitMap(t *testing.T) {
	five, zero := 5, 0
	meta := map[string]any{googlevideos.MetaCampaignLimits: map[string]any{"7": float64(2), "8": float64(3)}}
	m := withCampaignLimit(meta, "7", &five)
	if m["7"] != 5 || m["8"] != float64(3) {
		t.Fatalf("set: %v", m)
	}
	if m = withCampaignLimit(map[string]any{googlevideos.MetaCampaignLimits: m}, "8", nil); len(m) != 1 || m["8"] != nil {
		t.Fatalf("cleared: %v", m)
	}
	if m = withCampaignLimit(nil, "9", &zero); m["9"] != 0 {
		t.Fatalf("zero is a real choice: %v", m)
	}
	// The original account metadata is never changed in place.
	if meta[googlevideos.MetaCampaignLimits].(map[string]any)["7"] != float64(2) {
		t.Fatal("copied, not changed")
	}
}

func TestVideoTestSourceAndLinks(t *testing.T) {
	groups := []google.AssetGroup{
		{ID: "1", CampaignID: "9", Name: "Other", Count: map[string]int{"YOUTUBE_VIDEO": 2}},
		{ID: "2", CampaignID: "7", Name: "No videos", Count: map[string]int{}},
		{ID: "3", CampaignID: "7", Name: "Asset Group 1 (no videos of ours, Google video test)", Count: map[string]int{"YOUTUBE_VIDEO": 1}},
		{ID: "4", CampaignID: "7", Name: "Asset Group 1", Count: map[string]int{"YOUTUBE_VIDEO": 3}},
	}
	if g, ok := videoTestSource(groups, "7"); !ok || g.ID != "4" {
		t.Fatalf("source %+v %v: the campaign's group with our videos, never a test group", g, ok)
	}
	if _, ok := videoTestSource(groups, "5"); ok {
		t.Fatal("no group in that campaign")
	}
	links := videoTestLinks([]google.GroupLink{{Asset: "a1", FieldType: "HEADLINE"}, {Asset: "a2", FieldType: "YOUTUBE_VIDEO"},
		{Asset: "a3", FieldType: "LOGO"}, {Asset: "a4", FieldType: "YOUTUBE_VIDEO"}})
	if len(links) != 2 || links[0].FieldType != "HEADLINE" || links[1].FieldType != "LOGO" {
		t.Fatalf("links %+v: every asset but our videos", links)
	}
}

// The test group copies the group without our videos, with the same final URL, is logged with
// Undo, is never made twice, and Undo removes only the test group.
func TestVideoTestGroupMadeLoggedAndUndone(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Video Test").SetSlug("vt-" + tid.String()[:8]).SetBusinessType("retail").ExecX(ctx)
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
			"asset_group": `{"results":[{"assetGroup":{"id":"44","finalUrls":["https://hadia.example/registry"]}}]}`,
			"asset_group_asset": `{"results":[{"assetGroupAsset":{"asset":"customers/1/assets/11","fieldType":"HEADLINE"}},` +
				`{"assetGroupAsset":{"asset":"customers/1/assets/12","fieldType":"YOUTUBE_VIDEO"}},{"assetGroupAsset":{"asset":"customers/1/assets/13","fieldType":"LOGO"}}]}`,
			"asset_group_signal": `{"results":[{"assetGroupSignal":{"searchTheme":{"text":"wedding registry"}}}]}`,
		},
		write: `{"results":[{"resourceName":"customers/1/assetGroups/88"}],"mutateOperationResponses":[{"assetGroupResult":{"resourceName":"customers/1/assetGroups/88"}}]}`,
	}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Portal: "https://app.example"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	g := google.AssetGroup{ID: "44", Name: "Asset Group 1", CampaignID: "7", CampaignName: "Gifts"}
	if _, err := o.VideoTestGroup(ctx, ads, a, google.AssetGroup{ID: "45", CampaignID: "7"}); !errors.Is(err, errNotNow) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("a group the campaign does not hold: %v", err)
	}

	c, err := o.VideoTestGroup(ctx, ads, a, g)
	if err != nil || c.Status != ChangeApplied || c.Undo["new_group"] != "customers/1/assetGroups/88" {
		t.Fatalf("made: %+v %v", c, err)
	}
	var create string
	for _, w := range f.writes {
		if strings.Contains(w, "googleAds:mutate") {
			create = w
		}
	}
	if !strings.Contains(create, "https://hadia.example/registry") || !strings.Contains(create, "assets/11") ||
		!strings.Contains(create, "assets/13") || strings.Contains(create, "assets/12") || !strings.Contains(create, "wedding registry") {
		t.Fatalf("the copy keeps the link, texts, logo and themes and leaves our video out: %s", create)
	}
	if strings.Contains(create, "campaignBudget") {
		t.Fatal("the budget is never touched")
	}
	// Never made twice for the same group.
	if _, err := o.VideoTestGroup(ctx, ads, a, g); !errors.Is(err, errNotNow) {
		t.Fatalf("second test: %v", err)
	}
	// Undo removes the test group, nothing else.
	row := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindVideoTest)).OnlyX(ctx)
	n := len(f.writes)
	if _, err := ApplyAction(ctx, ads, a.ExternalID, changeOf(row), "undo", nil); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != n+1 || !strings.Contains(f.writes[n], "assetGroups:mutate") || !strings.Contains(f.writes[n], `"remove":"customers/1/assetGroups/88"`) {
		t.Fatalf("undo writes: %v", f.writes[n:])
	}
}
