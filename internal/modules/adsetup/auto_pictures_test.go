package adsetup

import (
	"context"
	"errors"
	"image"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Google-first mode with every picture on: each shape gets the pictures the group lacks, one
// logged change per shape with Undo; a picture already there, too small or unreadable stays out,
// and the same batch is never sent twice.
func TestFillPicturesGoogleFirst(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Pictures").SetSlug("gp-" + tid.String()[:8]).SetBusinessType("retail").ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	f := &fake{write: `{"mutateOperationResponses":[{"assetGroupAssetResult":{"resourceName":"customers/1/assetGroupAssets/9~1~MARKETING_IMAGE"}}]}`}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop()}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	big := func(ctx context.Context) (image.Image, error) { return image.NewRGBA(image.Rect(0, 0, 1200, 1200)), nil }
	pics := []Picture{
		{ID: "brand-person", URL: "https://x/p.jpg", Width: 1200, Height: 1200, load: big},
		{ID: "brand-had", URL: "https://x/h.jpg", Width: 1200, Height: 1200, load: big},
		{ID: "brand-tiny", URL: "https://x/t.jpg", Width: 100, Height: 100, load: big},
		{ID: "brand-gone", URL: "https://x/g.jpg", load: func(context.Context) (image.Image, error) { return nil, errors.New("404") }},
	}
	g := google.AssetGroup{ID: "9", Name: "Group", CampaignID: "7", CampaignName: "Gifts", Count: map[string]int{"MARKETING_IMAGE": 1},
		Names: map[string]bool{pictureName(materialKinds[findKind(t, "MARKETING_IMAGE")], pics[1]): true}}

	o.fillPictures(ctx, ads, a, g, pics)
	if len(f.writes) != 3 {
		t.Fatalf("one write per shape: %d", len(f.writes))
	}
	for _, w := range f.writes {
		if !strings.Contains(w, "MarketFlow brand-person") || strings.Contains(w, "brand-tiny") || strings.Contains(w, "brand-gone") {
			t.Fatalf("the person's picture goes, the tiny and unreadable ones do not: %.300s", w)
		}
	}
	if strings.Contains(f.writes[0], "MarketFlow brand-had landscape") {
		t.Fatal("a picture the group has is not sent again")
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindGroupAssets)).AllX(ctx)
	if len(rows) != 3 || changeOf(rows[0]).Status != ChangeApplied || changeOf(rows[0]).Undo["asset_group_assets"] == nil {
		t.Fatalf("logged with Undo: %d", len(rows))
	}
	n := len(f.writes)
	g.Names = map[string]bool{}
	o.fillPictures(ctx, ads, a, g, pics)
	if len(f.writes) != n {
		t.Fatal("the same batch is never sent twice")
	}
}

func findKind(t *testing.T, field string) int {
	for i, k := range materialKinds {
		if k.Field == field {
			return i
		}
	}
	t.Fatalf("no kind %s", field)
	return 0
}
