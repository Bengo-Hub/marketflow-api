package creative

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

func signAll(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = "https://media.example.com/" + k + "?sig=1"
	}
	return out
}

// The sources come in the order of trust, a picture found twice is offered once, and a website
// picture already stored as a brand picture is offered as the stored copy at the website's place.
func TestAssembleCandidatesOrderDedupeAndCap(t *testing.T) {
	reads := pageReads{
		OfferingPage: []brandimages.Pick{{URL: "https://shop.example.com/p/soap.jpg", Page: "https://shop.example.com/p", Section: "hero"},
			{URL: "https://shop.example.com/a.jpg#x"}},
		Website: []brandimages.Pick{{URL: "https://SHOP.example.com/a.jpg"}, {URL: "https://shop.example.com/stored.jpg"},
			{URL: "https://shop.example.com/team.jpg"}},
	}
	brand := []brandPic{{ID: "b1", Key: "k1"}, {ID: "b2", Key: "k2", Source: "https://shop.example.com/stored.jpg"}}
	rules := defaultAssetRules
	got := assembleCandidates([]string{"https://inv.example.com/1.jpg", "not a link", "https://inv.example.com/1.jpg"}, reads, brand, rules, signAll)

	want := []struct{ source, url, brand string }{
		{AssetFromOffering, "https://inv.example.com/1.jpg", ""},
		{AssetFromOfferingPage, "https://shop.example.com/p/soap.jpg", ""},
		{AssetFromOfferingPage, "https://shop.example.com/a.jpg#x", ""},
		{AssetFromWebsite, "https://media.example.com/k2?sig=1", "b2"},
		{AssetFromWebsite, "https://shop.example.com/team.jpg", ""},
		{AssetFromBrand, "https://media.example.com/k1?sig=1", "b1"},
	}
	if len(got.Candidates) != len(want) {
		t.Fatalf("got %d candidates: %+v", len(got.Candidates), got.Candidates)
	}
	for i, w := range want {
		c := got.Candidates[i]
		if c.Source != w.source || c.URL != w.url || c.BrandImageID != w.brand {
			t.Fatalf("candidate %d = %+v, want %+v", i, c, w)
		}
		if c.Preselected != (i < rules.Preselect) {
			t.Fatalf("candidate %d preselected = %v", i, c.Preselected)
		}
	}

	rules.Max, rules.Preselect = 3, 2
	capped := assembleCandidates([]string{"https://inv.example.com/1.jpg"}, reads, brand, rules, signAll)
	if len(capped.Candidates) != 3 || capped.Candidates[2].Source != AssetFromOfferingPage {
		t.Fatalf("cap: %+v", capped.Candidates)
	}
	if !capped.Candidates[1].Preselected || capped.Candidates[2].Preselected {
		t.Fatalf("preselect: %+v", capped.Candidates)
	}
	if len(capped.NotGathered) == 0 || capped.Limits["video_photos"] != maxAdPhotos {
		t.Fatalf("response fields: %+v", capped)
	}
}

// Brand pictures whose links cannot be signed are left out rather than offered broken.
func TestAssembleCandidatesUnsignedBrand(t *testing.T) {
	got := assembleCandidates(nil, pageReads{}, []brandPic{{ID: "b1", Key: "k1"}}, defaultAssetRules, nil)
	if len(got.Candidates) != 0 {
		t.Fatalf("unsigned brand picture offered: %+v", got.Candidates)
	}
}

func TestAssetRulesFromConfig(t *testing.T) {
	r := assetRulesFrom(map[string]any{"max": float64(10), "preselect": float64(3), "cache_hours": float64(2),
		"retry_minutes": float64(5), "read_seconds": float64(8)})
	if r.Max != 10 || r.Preselect != 3 || r.CacheFor != 2*time.Hour || r.RetryFor != 5*time.Minute || r.Read != 8*time.Second {
		t.Fatalf("rules: %+v", r)
	}
	bad := assetRulesFrom(map[string]any{"max": float64(0), "preselect": "four", "read_seconds": float64(600)})
	if bad != defaultAssetRules {
		t.Fatalf("out of range values must fall back: %+v", bad)
	}
	small := assetRulesFrom(map[string]any{"max": float64(2), "preselect": float64(4)})
	if small.Preselect != 2 {
		t.Fatalf("preselect above max: %+v", small)
	}
}

// fakeReader fails every read, the way a site that is down does.
type fakeReader struct {
	sites    []string
	siteErr  error
	readErr  error
	reads    int
	lastPage []string
}

func (f *fakeReader) SiteAddresses(context.Context, uuid.UUID) ([]string, error) { return f.sites, f.siteErr }
func (f *fakeReader) ReadPictures(_ context.Context, _ uuid.UUID, pages []string, _ bool) ([]brandimages.Pick, error) {
	f.reads++
	f.lastPage = pages
	return nil, f.readErr
}
func (f *fakeReader) ImportFromPages(context.Context, uuid.UUID, []string) (brandimages.ImportResult, error) {
	return brandimages.ImportResult{}, nil
}

// A site that cannot be read gives up after one read per page, says so in plain words and is
// kept only for the short retry wait.
func TestReadPagesGiveUp(t *testing.T) {
	rd := &fakeReader{sites: []string{"https://shop.example.com/"}, readErr: brandimages.ErrSiteUnreadable}
	f := NewAssetFinder(nil, rd, nil, nil, zap.NewNop())
	got := f.readPages(context.Background(), uuid.New(), "https://shop.example.com/p/soap", time.Second)
	if rd.reads != 2 {
		t.Fatalf("want one read of the offering page and one of the website, got %d", rd.reads)
	}
	if len(got.Notes) != 2 || !got.HasSite || len(got.OfferingPage)+len(got.Website) != 0 {
		t.Fatalf("give-up reads: %+v", got)
	}
	if readsTTL(got, defaultAssetRules) != defaultAssetRules.RetryFor {
		t.Fatal("failed reads must be kept only for the retry wait")
	}
	if readsTTL(pageReads{}, defaultAssetRules) != defaultAssetRules.CacheFor {
		t.Fatal("good reads are kept for the full cache time")
	}

	none := &fakeReader{siteErr: brandimages.ErrNoSite}
	quiet := NewAssetFinder(nil, none, nil, nil, zap.NewNop()).readPages(context.Background(), uuid.New(), "", time.Second)
	if none.reads != 0 || len(quiet.Notes) != 0 || quiet.HasSite {
		t.Fatalf("no website is not an error: reads %d, %+v", none.reads, quiet)
	}

	broken := &fakeReader{siteErr: errors.New("auth down")}
	_ = NewAssetFinder(nil, broken, nil, nil, zap.NewNop()).readPages(context.Background(), uuid.New(), "", time.Second)
	if broken.reads != 0 {
		t.Fatal("no reads without website addresses")
	}
}

// Brand pictures ticked in the picker come back as links and are kept by key; other links stay.
func TestSplitBrandLinks(t *testing.T) {
	tid := uuid.New()
	other := uuid.New()
	key := brandimages.Prefix(tid) + "abc.jpg"
	own := map[string]bool{key: true}
	photos := []string{
		"https://inv.example.com/1.jpg",
		"https://r2.example.com/bucket/" + key + "?X-Amz-Signature=1",
		"https://r2.example.com/bucket/" + brandimages.Prefix(other) + "abc.jpg?sig=2",
		"https://r2.example.com/bucket/" + brandimages.Prefix(tid) + "gone.jpg?sig=3",
	}
	rest, keys := splitBrandLinks(photos, tid, own)
	if len(keys) != 1 || keys[0] != key {
		t.Fatalf("keys: %v", keys)
	}
	if len(rest) != 3 || rest[0] != photos[0] || rest[1] != photos[2] || rest[2] != photos[3] {
		t.Fatalf("rest: %v", rest)
	}
}
