package adsetup

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

const logoWrite = `{"mutateOperationResponses":[{"assetResult":{"resourceName":"customers/1/assets/3"}},` +
	`{"campaignAssetResult":{"resourceName":"customers/1/campaignAssets/7~3~LOGO"}},{"assetGroupAssetResult":{"resourceName":"customers/1/assetGroupAssets/44~3~LANDSCAPE_LOGO"}}]}`

// A campaign with brand guidelines gets both shapes on the campaign; one without gets them on its
// groups, never more than Google's 5 a shape. A second run adds nothing.
func TestLogosFillWhatIsMissingOnce(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	logo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		m := image.NewNRGBA(image.Rect(0, 0, 600, 200))
		for i := range m.Pix {
			m.Pix[i] = 255
		}
		m.SetNRGBA(300, 100, color.NRGBA{R: 200, A: 255})
		_ = png.Encode(w, m)
	}))
	defer logo.Close()
	for _, c := range []struct {
		name, campaign string
		count          map[string]int
		want, never    []string
		writes         int
	}{
		{"guidelines on", `{"results":[{"campaign":{"id":"7","brandGuidelinesEnabled":true}}]}`, map[string]int{},
			[]string{`"campaignAssetOperation"`, `"fieldType":"LOGO"`, `"fieldType":"LANDSCAPE_LOGO"`}, []string{`"assetGroupAssetOperation"`}, 2},
		{"guidelines off, square logo there", `{"results":[{"campaign":{"id":"7"}}]}`, map[string]int{"LOGO": 1},
			[]string{`"assetGroupAssetOperation"`, `"fieldType":"LANDSCAPE_LOGO"`, `"fieldType":"LOGO"`}, []string{`"campaignAssetOperation"`}, 2},
		{"every place taken", `{"results":[{"campaign":{"id":"7"}}]}`, map[string]int{"LOGO": 5, "LANDSCAPE_LOGO": 4},
			[]string{`"fieldType":"LANDSCAPE_LOGO"`}, []string{`"fieldType":"LOGO"`, "With more space"}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			tid := uuid.New()
			tn := db.Tenant.Create().SetID(tid).SetName("Hadia Test").SetSlug("logo-" + tid.String()[:8]).SetBusinessType("generic").
				SetMetadata(map[string]any{"logo_url": logo.URL}).SaveX(ctx)
			a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").
				SetStatus("active").SetDisplayName("Ads").SaveX(ctx)
			t.Cleanup(func() {
				_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
				_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
				_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
			})
			f := &fake{reads: map[string]string{"campaign": c.campaign, "campaign_asset": `{}`}, write: logoWrite}
			srv := f.server(t)
			o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop(), Fetch: logo.Client()}, Logger: zap.NewNop()}
			ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
			groups := []google.AssetGroup{{ID: "44", Name: "Main", CampaignID: "7", CampaignName: "Gifts", Count: c.count}}
			for run := 0; run < 2; run++ {
				if err := o.logos(ctx, ads, a, tn, groups); err != nil {
					t.Fatal(err)
				}
			}
			all := strings.Join(f.writes, "\n")
			if len(f.writes) != c.writes {
				t.Fatalf("%d writes, want %d (a second run must add nothing)", len(f.writes), c.writes)
			}
			for _, w := range c.want {
				if !strings.Contains(all, w) {
					t.Errorf("no write with %s", w)
				}
			}
			for _, w := range c.never {
				if strings.Contains(all, w) {
					t.Errorf("unexpected write with %s", w)
				}
			}
			rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).AllX(ctx)
			for _, r := range rows {
				ch := changeOf(r)
				if ch.Status != ChangeApplied || len(ch.Undo) == 0 {
					t.Fatalf("change %+v cannot be undone", ch)
				}
				before := len(f.writes)
				if _, err := ApplyAction(ctx, ads, "1", ch, "undo", nil); err != nil || len(f.writes) != before+1 || !strings.Contains(f.writes[before], `"remove"`) {
					t.Fatalf("undo: %v", err)
				}
			}
		})
	}
}

// Logos on the campaign count in each of its groups.
func TestAssetsViewCountsCampaignLogos(t *testing.T) {
	v := assetsView([]google.GroupDetail{{ID: "44"}}, nil, []google.AssetRow{{FieldType: "LOGO", Source: google.SourceOurs}})
	if v[0].Counts["LOGO"].Ours != 1 || v[0].Counts["LANDSCAPE_LOGO"].Ours != 0 {
		t.Fatalf("counts %+v", v[0].Counts)
	}
}
