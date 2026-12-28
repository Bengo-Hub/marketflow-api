package adsetup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/funnels"
)

// funnelSetup is recheckSetup with offerings and a maker of lead pages.
func funnelSetup(t *testing.T, f *fake) (*AutoOptimiser, google.Ads, *ent.ConnectedAccount, *ent.Tenant) {
	t.Helper()
	db, a, tid := recheckSetup(t)
	ctx := context.Background()
	tn := db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{"offerings": []any{
		map[string]any{"name": "Bright Toothgel", "description": "Aloe and mint, no fluoride", "image_url": "/forever/toothgel.webp"},
		map[string]any{"name": "Aloe Lips"}, map[string]any{"name": "Garden tools"}}}).SaveX(ctx)
	t.Cleanup(func() { _, _ = db.Funnel.Delete().Where(funnel.TenantID(tid)).Exec(ctx) })
	srv := f.server(t)
	return &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Portal: "https://app.example", Funnels: funnels.NewService(db, zap.NewNop())},
		google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}, a, tn
}

func onlyFunnel(t *testing.T, db *ent.Client, tid uuid.UUID) *ent.Funnel {
	t.Helper()
	return db.Funnel.Query().Where(funnel.TenantID(tid)).OnlyX(context.Background())
}

// Owner, 2026-12-28: a running campaign made on Google had no page that asks for a name and a phone
// number. One is made from the offerings its texts name, once, and taken away on Undo for good.
func TestLeadFunnelForACampaign(t *testing.T) {
	o, _, a, tn := funnelSetup(t, &fake{})
	ctx := context.Background()
	db := o.H.DB
	groups := []google.AssetGroup{{ID: "44", CampaignID: "7", CampaignName: "Nairobi CBD", Texts: map[string]bool{"Try Bright Toothgel today": true, "Bright Toothgel and Aloe Lips": true}}}
	urls := map[string][]string{"44": nil}
	for range 2 {
		if err := o.leadFunnels(ctx, a, tn, groups, urls, ""); err != nil {
			t.Fatal(err)
		}
	}
	f := onlyFunnel(t, db, tn.ID)
	if f.Status != "published" || strings.HasPrefix(f.Name, "Ad: ") || f.Metadata["headline"] != "Bright Toothgel and Aloe Lips" ||
		f.Metadata["hero_image_url"] != "https://app.example/forever/toothgel.webp" || f.Metadata[funnels.MetaAdCampaign] != "google:7" ||
		f.Metadata["description"] != "- Bright Toothgel: Aloe and mint, no fluoride\n- Aloe Lips" {
		t.Fatalf("page %q %s %v", f.Name, f.Status, f.Metadata)
	}
	page := "https://app.example/f/" + f.Slug
	if got := o.campaignPageOf(ctx, tn)("7", "anything"); got != page {
		t.Fatalf("the campaign opens %q", got)
	}
	if got := o.campaignPageOf(ctx, tn)("8", "Garden tools"); got == page {
		t.Fatal("another campaign got this campaign's page")
	}
	c := changeOf(db.AuditLog.Query().Where(auditlog.TenantIDEQ(tn.ID), payloadIs("kind", KindLeadFunnel)).OnlyX(ctx))
	if c.Status != ChangeApplied || pageOf(c) != page {
		t.Fatalf("record %+v", c)
	}
	u, err := o.undoFunnel(ctx, a, c)
	if err != nil || u.Status != ChangeUndone || o.campaignPage(ctx, tn, "7") != "" {
		t.Fatalf("undo %+v %v", u, err)
	}
}

// Nothing is made for a campaign that opens a page somebody chose, one whose links are unknown, and
// one whose texts name nothing the business sells.
func TestNoLeadFunnelWhenNotNeeded(t *testing.T) {
	o, ads, a, tn := funnelSetup(t, &fake{reads: map[string]string{"asset_group": `{"results":[{"assetGroup":{"id":"44","name":"Main","status":"ENABLED"},"campaign":{"id":"7","name":"Nairobi CBD","status":"ENABLED"}}]}`, "asset_group_asset": `{}`}})
	ctx := context.Background()
	group := func(text string) []google.AssetGroup {
		return []google.AssetGroup{{ID: "44", CampaignID: "7", CampaignName: "Nairobi CBD", Texts: map[string]bool{text: true}}}
	}
	for name, c := range map[string]struct {
		text string
		urls map[string][]string
	}{
		"own page": {"Bright Toothgel", map[string][]string{"44": {"https://shop.example/toothgel"}}},
		"unknown":  {"Bright Toothgel", map[string][]string{}},
		"no offer": {"Explore Arctic Sea", map[string][]string{"44": nil}},
	} {
		if err := o.leadFunnels(ctx, a, tn, group(c.text), c.urls, ""); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if n := o.H.DB.Funnel.Query().Where(funnel.TenantID(tn.ID)).CountX(ctx); n != 0 {
		t.Fatalf("%d pages made", n)
	}
	// The owner's own press says why.
	if _, _, _, err := o.LinkLeadPage(ctx, ads, a, tn, "7"); !errors.Is(err, errNoOffering) {
		t.Fatalf("press: %v", err)
	}
}

// The owner's press makes the page and, for a campaign that opens the Business Profile, a new asset
// group that opens it. A second press changes nothing.
func TestLinkLeadPage(t *testing.T) {
	f := &fake{
		reads: map[string]string{
			"asset_group": `{"results":[{"assetGroup":{"id":"44","name":"Main","status":"ENABLED"},"campaign":{"id":"7","name":"Bright Toothgel Nairobi","status":"ENABLED"}}]}`,
			"asset_group_asset": `{"results":[{"assetGroup":{"id":"44"},"assetGroupAsset":{"asset":"customers/1/assets/11","fieldType":"HEADLINE"},"asset":{"textAsset":{"text":"Bright Toothgel"}}},` +
				`{"assetGroup":{"id":"44"},"assetGroupAsset":{"asset":"customers/1/assets/12","fieldType":"MARKETING_IMAGE"}}]}`,
			"asset_group_signal": `{}`, "campaign_asset": `{}`, "customer_asset": `{}`, "campaign": `{}`,
		},
		write: `{"mutateOperationResponses":[{"assetGroupResult":{"resourceName":"customers/1/assetGroups/88"}}]}`,
	}
	o, ads, a, tn := funnelSetup(t, f)
	ctx := context.Background()
	page, linked, refused, err := o.LinkLeadPage(ctx, ads, a, tn, "7")
	if err != nil || linked != 1 || len(refused) != 0 {
		t.Fatalf("%q %d %v %v", page, linked, refused, err)
	}
	if fn := onlyFunnel(t, o.H.DB, tn.ID); page != "https://app.example/f/"+fn.Slug || fn.Metadata["headline"] != "Bright Toothgel" {
		t.Fatalf("page %q, funnel %v", page, fn.Metadata)
	}
	made := func() (n int) {
		for _, w := range f.writes {
			if strings.Contains(w, "assetGroupOperation") && strings.Contains(w, page) {
				n++
			}
		}
		return n
	}
	if made() != 1 {
		t.Fatalf("writes %v", f.writes)
	}
	if _, linked, _, err = o.LinkLeadPage(ctx, ads, a, tn, "7"); err != nil || linked != 1 || made() != 1 {
		t.Fatalf("second press: %d %v, %d groups", linked, err, made())
	}
	// The ads open the page now, so its Undo asks to undo that first.
	c := changeOf(o.H.DB.AuditLog.Query().Where(auditlog.TenantIDEQ(tn.ID), payloadIs("kind", KindLeadFunnel)).OnlyX(ctx))
	if _, err := o.undoFunnel(ctx, a, c); !errors.Is(err, errPageInUse) {
		t.Fatalf("undo of a page in use: %v", err)
	}
}

// A form MarketFlow added before its forms had a name gets one, once.
func TestLeadFormGetsAName(t *testing.T) {
	f := &fake{reads: recheckReads(), write: `{"results":[{"resourceName":"customers/1/assets/9"}]}`}
	o, ads, a, tn := funnelSetup(t, f)
	ctx := context.Background()
	f.reads["campaign_asset"] = `{"results":[{"campaignAsset":{"fieldType":"LEAD_FORM"},"asset":{"id":"9","resourceName":"customers/1/assets/9","leadFormAsset":{"deliveryMethods":[{"webhook":{"advertiserWebhookUrl":"https://api.example` + hookPath + a.ID.String() + `"}}]}}}]}`
	g := google.AssetGroup{CampaignID: "7", CampaignName: "Nairobi CBD"}
	o.log(ctx, a, Change{CampaignID: "7", Kind: KindLeadForm, Key: KindLeadForm + ":7", Status: ChangeApplied, Undo: map[string]any{"campaign_assets": []string{"x"}}})
	for range 2 {
		if err := o.nameLeadForm(ctx, ads, a, tn, g); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.writes) != 1 || !strings.Contains(f.writes[0], "lead form, Nairobi CBD, ") || !strings.Contains(f.writes[0], `"updateMask":"name"`) {
		t.Fatalf("writes %v", f.writes)
	}
}
