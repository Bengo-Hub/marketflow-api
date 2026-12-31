package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

func TestOfficialSitesAllowList(t *testing.T) {
	domains := []string{"foreverliving.com"}
	for link, want := range map[string]bool{
		"https://www.foreverliving.com/img/aloe-vera-gel.png":    true,
		"https://shop.foreverliving.com/retail/entry/Shop.do":    true,
		"https://foreverliving.com/x.jpg":                        true,
		"http://www.foreverliving.com/x.jpg":                     false, // https only
		"https://foreverliving.com.evil.example/aloe.jpg":        false,
		"https://notforeverliving.com/aloe.jpg":                  false,
		"https://cdn.example.com/foreverliving.com/aloe-gel.jpg": false,
	} {
		if allowedHost(link, domains) != want {
			t.Errorf("allowedHost(%q) = %v", link, !want)
		}
	}
}

// A product's photo must name every distinguishing word of the product, never by synonym, and
// come from an official domain.
func TestMatchProductPhotos(t *testing.T) {
	picks := []brandimages.Pick{
		{URL: "https://cdn.example.com/aloe-vera-gel.png", Page: "https://www.foreverliving.com/"}, // not official
		{URL: "https://www.foreverliving.com/img/children-learning.jpg", Alt: "children at school"},
		{URL: "https://www.foreverliving.com/img/p015.png", Alt: "Forever Aloe Vera Gel 1L", Page: "https://shop.foreverliving.com/"},
		{URL: "https://www.foreverliving.com/img/aloe-mango.png", Page: "https://shop.foreverliving.com/"},
		{URL: "https://www.foreverliving.com/img/daily-routine.jpg"},
		{URL: "https://www.foreverliving.com/img/logo.png", Page: "https://www.foreverliving.com/products/aloe-berry-nectar"},
	}
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	got := matchProductPhotos(flp.OfficialProductCatalog, picks, []string{"foreverliving.com"}, now)
	if g := got["015"]; g.URL != "https://www.foreverliving.com/img/p015.png" || g.ReadAt != "2026-12-03T09:00:00Z" {
		t.Fatalf("Aloe Vera Gel = %+v", g)
	}
	// The shop does not list Aloe Mango, so it is kept under its name.
	if got["forever aloe mango"].URL != "https://www.foreverliving.com/img/aloe-mango.png" {
		t.Fatalf("Aloe Mango = %+v", got["forever aloe mango"])
	}
	if _, ok := got["354"]; ok {
		t.Fatal("Forever Kids matched a picture of children by synonym")
	}
	if _, ok := got["439"]; ok {
		t.Fatal("Forever Daily matched a picture without Forever in it")
	}
	if _, ok := got["034"]; ok {
		t.Fatal("a logo matched by its page's address")
	}
}

func TestCatalogueProduct(t *testing.T) {
	if p, ok := catalogueProduct(map[string]any{"flp_item_code": "034", "name": "anything"}); !ok || p.Name != "Aloe Berry Nectar" {
		t.Fatalf("by item code = %+v %v", p, ok)
	}
	if p, ok := catalogueProduct(map[string]any{"name": "Forever Aloe Vera Gel 1L"}); !ok || p.ItemCode != "015" {
		t.Fatalf("by name = %+v %v", p, ok)
	}
	if _, ok := catalogueProduct(map[string]any{"name": "Aloe Vera Gel and Berry Nectar combo"}); ok {
		t.Fatal("a combo name was taken for one product")
	}
	if _, ok := catalogueProduct(map[string]any{"name": "Shea butter"}); ok {
		t.Fatal("a product outside the catalogue matched")
	}
}

// keepPlatform restores a platform setting after a test.
func keepPlatform(t *testing.T, db *ent.Client, key string) {
	t.Helper()
	ctx := context.Background()
	before := svcconfig.Value(ctx, db, uuid.Nil, key)
	t.Cleanup(func() {
		if before == "" {
			_, _ = db.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).Exec(ctx)
			return
		}
		_ = svcconfig.SetPlatform(ctx, db, key, before, "")
	})
}

// An FLP tenant's ad offers the official photo of its product right after the offering's own
// photos; another tenant's does not. The photo is stored once at platform scope.
func TestOfficialPhotoFirstForFLPTenants(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	keepPlatform(t, db, FLPOfficialPhotosKey)
	photos, _ := json.Marshal(map[string]officialPhoto{"015": {URL: "https://www.foreverliving.com/img/p015.png", Alt: "Aloe Vera Gel"}})
	if err := svcconfig.SetPlatform(ctx, db, FLPOfficialPhotosKey, string(photos), "test"); err != nil {
		t.Fatal(err)
	}
	tid := tenantRow(t, db, map[string]any{})
	f := NewAssetFinder(db, nil, nil, nil, zap.NewNop())
	offering := map[string]any{"name": "Forever Aloe Vera Gel", "flp_item_code": "015"}
	tn, _ := db.Tenant.Get(ctx, tid)
	if got := f.officialPhotos(ctx, tn, offering); len(got) != 0 {
		t.Fatalf("a generic tenant got an official photo: %+v", got)
	}
	tn, err := db.Tenant.UpdateOneID(tid).SetBusinessType("flp").SetFboDistribID("254200047984").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	official := f.officialPhotos(ctx, tn, offering)
	if len(official) != 1 || official[0].Source != AssetFromOfficial || official[0].From != officialLabel {
		t.Fatalf("official = %+v", official)
	}
	reads := pageReads{Official: official, OfferingPage: []brandimages.Pick{{URL: "https://shop.example/gel.jpg", Alt: "gel"}}}
	out := assembleFor([]string{"https://shop.example/own.jpg"}, reads, nil, defaultAssetRules, func([]string) []string { return nil }, "Forever Aloe Vera Gel", "")
	if len(out.Candidates) < 2 || out.Candidates[0].Source != AssetFromOffering || out.Candidates[1].Source != AssetFromOfficial || !out.Candidates[1].Preselected {
		t.Fatalf("official photo not right after the offering's own: %+v", out.Candidates)
	}
	pages := flpPages(tn)
	if len(pages) != 2 || !strings.HasSuffix(pages[0], "/p/"+tn.Slug) || !strings.Contains(pages[1], "254200047984") {
		t.Fatalf("FLP pages = %v", pages)
	}
	if flpPages(&ent.Tenant{BusinessType: "generic"}) != nil {
		t.Fatal("a generic tenant has FLP pages")
	}
}

// The distributor's own pages are read with the website, once each.
func TestReadPagesAddsTheDistributorsPages(t *testing.T) {
	rd := &fakeReader{siteErr: brandimages.ErrNoSite}
	got := NewAssetFinder(nil, rd, nil, nil, zap.NewNop()).readPages(context.Background(), uuid.New(), "", time.Second,
		"https://marketflow.codevertexafrica.com/p/254200047984", "https://marketflow.codevertexafrica.com/p/254200047984")
	if rd.reads != 1 || len(rd.lastPage) != 1 || !got.HasSite {
		t.Fatalf("reads %d pages %v", rd.reads, rd.lastPage)
	}
}

// picksReader returns fixed pictures for the refresher.
type picksReader struct {
	picks []brandimages.Pick
	pages []string
}

func (p *picksReader) SiteAddresses(context.Context, uuid.UUID) ([]string, error) { return nil, nil }
func (p *picksReader) ReadPictures(_ context.Context, _ uuid.UUID, pages []string, _ bool) ([]brandimages.Pick, error) {
	p.pages = pages
	return p.picks, nil
}
func (p *picksReader) ImportFromPages(context.Context, uuid.UUID, []string) (brandimages.ImportResult, error) {
	return brandimages.ImportResult{}, nil
}

// The refresher reads only allow-listed pages, keeps earlier finds and stores at platform scope.
func TestOfficialPhotoRefresher(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	keepPlatform(t, db, FLPOfficialPhotosKey)
	keepPlatform(t, db, FLPOfficialSitesKey)
	sites := `{"domains":["foreverliving.com"],"pages":["https://www.foreverliving.com/","https://evil.example/forever"]}`
	if err := svcconfig.SetPlatform(ctx, db, FLPOfficialSitesKey, sites, "test"); err != nil {
		t.Fatal(err)
	}
	earlier, _ := json.Marshal(map[string]officialPhoto{"196": {URL: "https://www.foreverliving.com/img/freedom.png"}})
	if err := svcconfig.SetPlatform(ctx, db, FLPOfficialPhotosKey, string(earlier), "test"); err != nil {
		t.Fatal(err)
	}
	rd := &picksReader{picks: []brandimages.Pick{{URL: "https://www.foreverliving.com/img/aloe-berry-nectar.png"}}}
	r := &OfficialPhotoRefresher{DB: db, Pictures: rd, Logger: zap.NewNop()}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/flp/official-photos/refresh", nil))
	var res OfficialPhotoResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != http.StatusOK || res.Pages != 1 || res.Matched != 1 || res.Kept != 2 {
		t.Fatalf("refresh = %d %s", rec.Code, rec.Body)
	}
	if len(rd.pages) != 1 || rd.pages[0] != "https://www.foreverliving.com/" {
		t.Fatalf("pages read = %v", rd.pages)
	}
	var stored map[string]officialPhoto
	_ = json.Unmarshal([]byte(svcconfig.Value(ctx, db, uuid.Nil, FLPOfficialPhotosKey)), &stored)
	if stored["034"].URL == "" || stored["196"].URL == "" {
		t.Fatalf("stored = %+v", stored)
	}
}
