package adsetup

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// twoLines is a business that sells a till system and children's classes, with a published lead
// page for each and a newer one about something it no longer sells.
func twoLines(t *testing.T) (*AutoOptimiser, *ent.Tenant) {
	t.Helper()
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	tn := db.Tenant.Create().SetID(tid).SetName("Tillworks").SetSlug("two-" + tid.String()[:8]).SetBusinessType("generic").
		SetMetadata(map[string]any{"offerings": []any{map[string]any{"name": "POS System"}, map[string]any{"name": "Kids coding classes"}}}).SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.Funnel.Delete().Where(funnel.TenantID(tid)).Exec(ctx)
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	for _, f := range [][3]string{{"Ad: Video ad: POS", "pos", "POS System"}, {"Ad: kids remix 52s", "kids", "Kids coding classes"}, {"Ad: C9", "c9", "Forever C9 Combo"}} {
		db.Funnel.Create().SetTenantID(tid).SetName(f[0]).SetSlug(f[1] + "-" + tid.String()[:8]).SetStatus("published").
			SetMetadata(map[string]any{"headline": f[2]}).ExecX(ctx)
	}
	return &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Portal: "https://app.example"}, tn
}

// Each campaign gets the lead page about what it sells, and none when there is no such page.
func TestLeadPageIsAboutTheCampaign(t *testing.T) {
	o, tn := twoLines(t)
	pageFor := o.leadPageOf(context.Background(), tn)
	for about, want := range map[string]string{
		"Holiday campaign: coding classes for kids": "/f/kids-",
		"POS for shops":            "/f/pos-",
		"Tillworks brand campaign": "",
		"":                         "",
	} {
		got := pageFor(about)
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%q opens %q, want %q", about, got, want)
		}
	}
	// A page for everything (a Forever distributor's own page) is used whatever the campaign sells.
	o.LeadPage = func(context.Context, *ent.Tenant) string { return "https://app.example/p/1" }
	if got := o.leadPageOf(context.Background(), tn)("anything"); got != "https://app.example/p/1" {
		t.Errorf("one page gave %q", got)
	}
}

// Under an ad for the classes stand only pages about the classes and the website's general ones,
// with the headline visitors read.
func TestSubjectPages(t *testing.T) {
	o, tn := twoLines(t)
	p := loadProfile(context.Background(), tn, nil, nil)
	p.Pages = []Page{{"Prices", "https://app.example/prices"}, {"POS System", "https://app.example/pos"}}
	about := groupSubject(google.AssetGroup{CampaignName: "Holiday", Name: "Asset Group 1", Texts: map[string]bool{"kids coding classes in december": true}}, nil)
	var got []string
	for _, l := range subjectPages(tn, p, o.publishedPages(context.Background(), tn), about) {
		got = append(got, l.Text)
	}
	if s := strings.Join(got, "|"); s != "Kids coding classes|Prices" {
		t.Fatalf("pages %s", s)
	}
}

// A campaign that opens one of the business's own pages is right as it is.
func TestOwnPage(t *testing.T) {
	o := &AutoOptimiser{Portal: "https://app.example/"}
	if got := o.ownPage([]string{"https://shop.example/", "https://app.example/book/shop?utm_source=google"}); got != "https://app.example/book/shop?utm_source=google" {
		t.Errorf("own page %q", got)
	}
	if o.ownPage([]string{"https://shop.example/"}) != "" || (&AutoOptimiser{}).ownPage([]string{"/f/x"}) != "" {
		t.Error("another site counted as our page")
	}
}
