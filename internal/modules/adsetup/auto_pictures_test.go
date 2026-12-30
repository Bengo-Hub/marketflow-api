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
	big := func(ctx context.Context) (image.Image, error) {
		return image.NewRGBA(image.Rect(0, 0, 1200, 1200)), nil
	}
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

	// A batch Google refused because the group was full: the next run sends only what fits, on the
	// same record, and a group with all its pictures needs nothing more.
	const tall = "PORTRAIT_MARKETING_IMAGE"
	k := materialKinds[findKind(t, tall)]
	g = google.AssetGroup{ID: "10", Name: "Nearly full", CampaignID: "7", Count: map[string]int{"MARKETING_IMAGE": 13, "SQUARE_MARKETING_IMAGE": 5, tall: 1},
		Names: map[string]bool{}}
	refused := Change{CampaignID: "7", Kind: KindGroupAssets, Key: pictureBatch(g, k), Status: ChangeFailed, Title: "Added 10 tall pictures",
		Error: "google ads 400: Request contains an invalid argument. (RESOURCE_LIMIT at mutate_operations.asset_group_asset_operation)"}
	o.log(ctx, a, refused)
	o.fillPictures(ctx, ads, a, g, pics)
	if c, _ := o.lastChange(ctx, a, refused.Key); len(f.writes) != n+1 || c.Status != ChangeApplied || len(c.Attempts) != 1 || c.Title != "Added 1 tall picture to the ad group \"Nearly full\"" {
		t.Fatalf("%d writes, %+v", len(f.writes)-n, c)
	}
	g.Count[tall], g.Count["SQUARE_MARKETING_IMAGE"] = 2, 5
	open := refused
	open.Key = pictureBatch(g, k)
	o.log(ctx, a, open)
	o.fillPictures(ctx, ads, a, g, pics)
	if c, _ := o.lastChange(ctx, a, open.Key); len(f.writes) != n+1 || c.Status != ChangeResolved {
		t.Fatalf("a full group: %d writes, %+v", len(f.writes)-n, c)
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
