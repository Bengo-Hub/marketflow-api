package creative

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/pipeline"
	"github.com/bengobox/marketflow-api/internal/ent/pipelinestage"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/ent/shortlink"
	"github.com/bengobox/marketflow-api/internal/modules/funnels"
)

func postLinksFixture(t *testing.T, businessType string) (*ent.Client, *PostKit, uuid.UUID, *ent.CreativeVersion) {
	t.Helper()
	db := openDB(t)
	ctx := context.Background()
	tid := uuid.New()
	slug := "links-" + tid.String()[:8]
	db.Tenant.Create().SetID(tid).SetName("Links").SetSlug(slug).SetBusinessType(businessType).ExecX(ctx)
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Aloe gel").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video_ad").SetFormat("9:16").
		SetStatus("approved").SetCopy(map[string]any{"end_card": map[string]any{"headline": "Aloe gel", "cta": "Order"}}).SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.ShortLink.Delete().Where(shortlink.TenantID(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
		_, _ = db.PipelineStage.Delete().Where(pipelinestage.TenantID(tid)).Exec(ctx)
		_, _ = db.Pipeline.Delete().Where(pipeline.TenantID(tid)).Exec(ctx)
		_, _ = db.Funnel.Delete().Where(funnel.TenantID(tid)).Exec(ctx)
		_ = db.CreativeVersion.DeleteOneID(v.ID).Exec(ctx)
		_ = db.CreativeBrief.DeleteOneID(b.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	k := &PostKit{Svc: NewService(db, zap.NewNop()).WithLeadFunnels(funnels.NewService(db, zap.NewNop()).ForAds()), Base: "https://app.example"}
	return db, k, tid, v
}

// Each platform's post gets its own short link (tagged with that platform) inside its CTA line in
// place of the generic link; the same platform twice reuses its link; a platform switched off by
// the tenant keeps the caption as written; a tenant's own wording wins; a caption without the link
// is left alone.
func TestPlatformCaptionUsesShortLinkAndCTA(t *testing.T) {
	db, k, tid, v := postLinksFixture(t, "retail")
	ctx := context.Background()
	p, err := k.Preset(ctx, tid, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.LeadURL == "" || !strings.Contains(p.Caption, p.LeadURL) {
		t.Fatalf("preset %+v", p)
	}
	if len(p.PlatformLinks) != 4 || !strings.HasPrefix(p.PlatformLinks["tiktok"], "Link in bio, or type app.example/s/") {
		t.Fatalf("platform links %v", p.PlatformLinks)
	}
	tiktok := k.PlatformCaption(ctx, tid, v.ID, "tiktok", p.Caption)
	if strings.Contains(tiktok, p.LeadURL) || !strings.Contains(tiktok, p.PlatformLinks["tiktok"]) {
		t.Fatalf("tiktok caption %q", tiktok)
	}
	if again := k.PlatformCaption(ctx, tid, v.ID, "tiktok", p.Caption); again != tiktok {
		t.Fatalf("second post on the same platform: %q vs %q", again, tiktok)
	}
	links := db.ShortLink.Query().Where(shortlink.TenantID(tid)).AllX(ctx)
	if len(links) != 4 {
		t.Fatalf("one short link per platform, got %d", len(links))
	}
	for _, l := range links {
		if !strings.Contains(l.TargetURL, "utm_medium=social") || !strings.Contains(l.TargetURL, "/f/") {
			t.Fatalf("short link target %q", l.TargetURL)
		}
	}
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(PostLinkKeyPrefix + "youtube").SetConfigValue("off").ExecX(ctx)
	// The link stays as written; the platform's hashtags still close the post (post_tune.go).
	if got := k.PlatformCaption(ctx, tid, v.ID, "youtube", p.Caption); !strings.HasPrefix(got, p.Caption) || !strings.HasSuffix(got, strings.Join(p.Hashtags, " ")) {
		t.Fatalf("switched off: %q (tags %v)", got, p.Hashtags)
	}
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(PostLinkCTAKeyPrefix + "facebook").SetConfigValue("Order here: {link}").ExecX(ctx)
	if got := k.PlatformCaption(ctx, tid, v.ID, "facebook", p.Caption); !strings.Contains(got, "Order here: app.example/s/") {
		t.Fatalf("tenant wording: %q", got)
	}
	if got := k.PlatformCaption(ctx, tid, v.ID, "instagram", "My own words"); !strings.HasPrefix(got, "My own words") || strings.Contains(got, "/s/") {
		t.Fatalf("caption without the link: %q", got)
	}
}

// A Forever distributor's ads make no funnel: the post, the paid ad and the end card all link
// their own /p page with UTM tags.
func TestFLPAdsLinkTheProfilePage(t *testing.T) {
	db, k, tid, v := postLinksFixture(t, "flp")
	ctx := context.Background()
	p, err := k.Preset(ctx, tid, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := db.Funnel.Query().Where(funnel.TenantID(tid)).CountX(ctx); n != 0 {
		t.Fatalf("no funnel for a Forever tenant, got %d", n)
	}
	slug := db.Tenant.GetX(ctx, tid).Slug
	if !strings.HasPrefix(p.LeadURL, "https://app.example/p/"+slug+"?") || !strings.Contains(p.LeadURL, "utm_source=social") ||
		!strings.Contains(p.AdURL, "utm_medium=paid") || !strings.Contains(p.Caption, p.LeadURL) {
		t.Fatalf("preset %+v", p)
	}
	if shown, page := k.CardLink(ctx, v); page != "https://app.example/p/"+slug || shown == "" {
		t.Fatalf("end card %q %q", shown, page)
	}
	ig := k.PlatformCaption(ctx, tid, v.ID, "instagram", p.Caption)
	if !strings.Contains(ig, "Link in bio, or type app.example/s/") {
		t.Fatalf("instagram caption %q", ig)
	}
	l := db.ShortLink.Query().Where(shortlink.TenantID(tid), shortlink.TargetURLContains("utm_source=instagram")).OnlyX(ctx)
	if !strings.Contains(l.TargetURL, "/p/"+slug+"?") {
		t.Fatalf("short link target %q", l.TargetURL)
	}
}
