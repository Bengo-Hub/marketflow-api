package adsetup

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

func TestPickSitelinks(t *testing.T) {
	c := google.LinkCampaign{ID: "7", FinalURLs: []string{"https://www.shop.example/offer?utm_source=google&gclid=1"},
		Sitelinks: []google.Sitelink{{Text: "Prices", URL: "https://shop.example/prices"}}}
	pages := []google.Sitelink{
		{Text: "Our offer", URL: "https://shop.example/offer"},     // the page the ads open
		{Text: "All prices", URL: "https://shop.example/prices/"},  // linked already
		{Text: "prices", URL: "https://shop.example/price-list"},   // a text Google would see twice
		{Text: "Book a call", URL: "https://other.example/book/x"}, // another domain
		{Text: "A name that is far too long", URL: "https://shop.example/long"},
		{Text: "Contact", URL: "http://shop.example/contact"},
		{Text: "Repairs", URL: "https://shop.example/repairs"},
		{Text: "Taken out", URL: "https://shop.example/out"},
		{Text: "Ask a question", URL: "https://shop.example/offer?tab=support"},
		{Text: "Delivery", URL: "https://shop.example/delivery"},
	}
	taken := map[string]bool{"Taken out: https://shop.example/out": true}
	var got []string
	for _, l := range pickSitelinks(c, pages, taken, 5) {
		got = append(got, l.Text)
	}
	if s := strings.Join(got, "|"); s != "Repairs|Ask a question|Delivery" {
		t.Fatalf("picked %s", s)
	}
	if n := len(pickSitelinks(c, pages, taken, 1)); n != 1 {
		t.Fatalf("%d links for one place", n)
	}
	if n := len(pickSitelinks(c, pages, map[string]bool{"*": true}, 5)); n != 0 {
		t.Fatal("links added while the log could not be read")
	}
	if n := len(pickSitelinks(google.LinkCampaign{ID: "8"}, pages, nil, 5)); n != 0 {
		t.Fatal("links added to a campaign whose domain is not known")
	}
}

// Every product of a distributor has its own page address: the ones the campaign names come first, one
// the owner hides from the page is never linked, and a name too long for a sitelink is left out.
func TestProductPages(t *testing.T) {
	offers := []ProfileOffer{{Name: "Avocado Soap", Code: "284"}, {Name: "Aloe Lips", Code: "022"}, {Name: "Old Cream", Code: "1", Hidden: true},
		{Name: "Arctic Sea", Code: "376"}, {Name: "ARGI+"}, {Name: "A product name that is too long", Code: "9"}}
	texts := []string{"Forever Nairobi", "order arctic sea today", "arctic sea and aloe lips"}
	named, others := productPages("https://app.example/p/25420", "Glow", offers, texts)
	c := google.LinkCampaign{ID: "7", FinalURLs: []string{"https://app.example/p/25420"},
		Sitelinks: []google.Sitelink{{Text: "Soap", URL: "https://app.example/p/25420?product=284"}}}
	var got []string
	for _, l := range pickSitelinks(c, append(named, others...), nil, 9) {
		got = append(got, l.Text+" "+strings.TrimPrefix(l.URL, "https://app.example/p/25420"))
		if len(l.Line1) > 35 || len(l.Line2) > 35 || l.Line1 == "" || l.Line2 == "" {
			t.Errorf("lines of %s: %q %q", l.Text, l.Line1, l.Line2)
		}
	}
	if s := strings.Join(got, "|"); s != "Arctic Sea ?product=376|Aloe Lips ?product=022|ARGI+ ?product=ARGI%2B" {
		t.Fatalf("picked %s", s)
	}
	if a, b := productPages("", "Glow", offers, texts); a != nil || b != nil {
		t.Fatal("products linked without a page")
	}
}

// A campaign made outside MarketFlow gets the business's own pages and facts once; what the owner
// takes out stays out, and a page published later is added.
func TestSitelinksOnAnyCampaign(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	slug := "flp-" + tid.String()[:8]
	tn := db.Tenant.Create().SetID(tid).SetName("Herine Test").SetSlug(slug).SetBusinessType("flp").
		SetMetadata(map[string]any{"offerings": []any{map[string]any{"name": "Aloe Vera Gel"}, map[string]any{"name": "Bright Toothgel"}}}).SaveX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").
		SetStatus("active").SetDisplayName("Ads").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.Funnel.Delete().Where(funnel.TenantID(tid)).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	f := &fake{reads: map[string]string{
		"campaign":       `{"results":[{"campaign":{"id":"7","name":"Aloe","status":"ENABLED"}}]}`,
		"asset_group":    `{"results":[{"campaign":{"id":"7"},"assetGroup":{"finalUrls":["https://app.example/p/` + slug + `?utm_source=google"]}}]}`,
		"ad_group_ad":    `{}`,
		"campaign_asset": `{}`,
		"customer_asset": `{"results":[{"customerAsset":{"fieldType":"CALLOUT"},"asset":{"calloutAsset":{"calloutText":"Aloe Vera Gel"}}}]}`,
	}, write: `{"mutateOperationResponses":[{"campaignAssetResult":{"resourceName":"customers/1/campaignAssets/7~9~SITELINK"}}]}`}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Portal: "https://app.example/"}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	p := loadProfile(ctx, tn, nil, nil)
	run := func(want int) {
		t.Helper()
		if err := o.sitelinks(ctx, ads, a, tn, nil, p); err != nil || len(f.writes) != want {
			t.Fatalf("%d writes, want %d (%v): %v", len(f.writes), want, err, f.writes)
		}
	}
	run(2)
	links, callouts := f.writes[0], f.writes[1]
	for _, w := range []string{`"linkText":"Book a call"`, `https://app.example/book/` + slug, `"description2"`, `"linkText":"Ask a question"`, `?tab=support`, `"campaign":"customers/1/campaigns/7"`} {
		if !strings.Contains(links, w) {
			t.Errorf("no %s in %s", w, links)
		}
	}
	if strings.Contains(links, "See our products") {
		t.Error("the page the ads open is linked again")
	}
	if !strings.Contains(callouts, `"calloutText":"Bright Toothgel"`) || strings.Contains(callouts, "Aloe Vera Gel") {
		t.Errorf("callouts %s", callouts)
	}
	run(2) // nothing new

	// The owner takes the links out; a lead page published later still comes, the old ones do not.
	row := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("kind", KindSitelinks)).OnlyX(ctx)
	c, err := ApplyAction(ctx, ads, "1", changeOf(row), "undo", nil)
	if err != nil || c.Status != ChangeUndone || !strings.Contains(f.writes[2], `"remove"`) {
		t.Fatalf("undo %+v %v", c, err)
	}
	row.Update().SetPayload(c.payload()).ExecX(ctx)
	f.reads["campaign_asset"] = `{"results":[{"campaign":{"id":"7"},"campaignAsset":{"fieldType":"SITELINK"},"asset":{"finalUrls":["https://app.example/x"],"sitelinkAsset":{"linkText":"Mine"}}}]}`
	// The same link on the account six times over is still one link to the people who see the ad.
	again := `{"customerAsset":{"fieldType":"SITELINK"},"asset":{"finalUrls":["https://app.example/x"],"sitelinkAsset":{"linkText":"Mine"}}},`
	f.reads["customer_asset"] = `{"results":[` + strings.Repeat(again, 6) + `{"customerAsset":{"fieldType":"CALLOUT"},"asset":{"calloutAsset":{"calloutText":"Aloe Vera Gel"}}}]}`
	db.Funnel.Create().SetTenantID(tid).SetName("Ad: Video ad: Glow").SetSlug("glow-" + slug).SetStatus("published").
		SetMetadata(map[string]any{"headline": "Glow offer"}).ExecX(ctx)
	run(4)
	if last := f.writes[3]; !strings.Contains(last, `"linkText":"Glow offer"`) || strings.Contains(last, "Book a call") {
		t.Fatalf("after the undo: %s", last)
	}
}
