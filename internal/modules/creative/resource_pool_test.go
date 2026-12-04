package creative

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	flpseed "github.com/bengobox/marketflow-api/internal/flp/seed"
)

func TestShippedPoolsAreWellFormed(t *testing.T) {
	raw, err := flpseed.SeedFS.ReadFile("resource_pool.json")
	if err != nil {
		t.Fatal(err)
	}
	pools := map[string][]PoolItem{"flp": parsePoolSeed(raw).Items}
	cvx, err := tenantPoolSeeds.ReadFile("pools/codevertex.json")
	if err != nil {
		t.Fatal(err)
	}
	if s := parsePoolSeed(cvx); s.TenantSlug != "codevertex" {
		t.Fatalf("codevertex pool slug %q", s.TenantSlug)
	} else {
		pools["codevertex"] = s.Items
	}
	for name, items := range pools {
		if len(items) < 6 {
			t.Fatalf("%s pool has %d items", name, len(items))
		}
		seen := map[string]bool{}
		for _, it := range items {
			if it.ID == "" || seen[it.ID] || it.File == "" || it.Name == "" || it.Description == "" || len(it.Use) == 0 {
				t.Errorf("%s: incomplete or repeated item %+v", name, it.ID)
			}
			seen[it.ID] = true
			if it.Kind != "clip" && it.Kind != "photo" {
				t.Errorf("%s/%s: kind %q", name, it.ID, it.Kind)
			}
			if it.uses(PoolUseRemix) && cleanRemix(it.Remix) == nil {
				t.Errorf("%s/%s: offered as a remix without a usable style", name, it.ID)
			}
			for _, s := range it.Scenes {
				if s.EndS <= s.StartS || (it.Seconds > 0 && s.StartS >= it.Seconds) {
					t.Errorf("%s/%s: scene %q out of the clip", name, it.ID, s.Label)
				}
			}
			// Honest wording: the shared descriptions never promise a cure or an income.
			low := strings.ToLower(it.Description + " " + strings.Join(it.TranscriptKeywords, " "))
			for _, bad := range []string{"cures", "guaranteed income", "heals"} {
				if strings.Contains(low, bad) {
					t.Errorf("%s/%s says %q", name, it.ID, bad)
				}
			}
		}
	}
}

func TestOverlayPoolReplacesHidesAndAdds(t *testing.T) {
	base := []PoolItem{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}
	got := overlayPool(base, `{"items":[{"id":"a","name":"A2"},{"id":"b","hidden":true},{"id":"c","name":"C"},{"id":"z","hidden":true}]}`)
	if len(got) != 2 || got[0].Name != "A2" || got[1].ID != "c" {
		t.Fatalf("got %+v", got)
	}
	if again := overlayPool(base, "{not json"); len(again) != 2 || base[0].Name != "A" {
		t.Fatal("a bad row must change nothing, and the shipped list is never edited in place")
	}
}

func testPool() ResourcePool {
	return ResourcePool{Name: "flp", Label: "Forever resource", Source: AssetFromFLPPool,
		Items: []PoolItem{
			{ID: "nectar-pour", Kind: "clip", Name: "Nectar pour", Products: []string{"034"}, Seconds: 24.1, Use: []string{"scene", "remix"},
				Remix:  map[string]any{"format": "pour demo", "pacing": "one take"},
				Scenes: []PoolScene{{StartS: 0, EndS: 2, Label: "bottle and glass"}}},
			{ID: "gel-photo", Kind: "photo", Name: "Gel bottle", Products: []string{"015"}, Use: []string{"scene"}},
			{ID: "ai-style", Kind: "clip", Name: "AI style", Products: []string{"015"}, Use: []string{"remix"}, Remix: map[string]any{"format": "loop"}},
			{ID: "not-stored", Kind: "photo", Name: "Not stored", Products: []string{"034"}, Use: []string{"scene"}},
		},
		Files: map[string]PoolFile{
			"nectar-pour": {URL: "https://pub.example.com/marketflow/x/pool-videos/nectar.mp4"},
			"gel-photo":   {URL: "https://pub.example.com/marketflow/x/pool-images/gel.jpg"},
			"ai-style":    {URL: "https://pub.example.com/marketflow/x/pool-videos/ai.mp4"},
		}}
}

func TestPoolCandidatesOfferStoredScenesAndPinTheAdsProduct(t *testing.T) {
	got := poolCandidatesOf(testPool(), map[string]any{"name": "Aloe Berry Nectar", "flp_item_code": "034"})
	if len(got) != 2 {
		t.Fatalf("only stored scene items are offered: %+v", got)
	}
	clip, photo := got[0], got[1]
	if clip.Kind != "clip" || clip.DurationS != 24.1 || clip.pinned != poolPinnedFit || clip.Source != AssetFromFLPPool || clip.From != "Nectar pour" {
		t.Fatalf("clip candidate %+v", clip)
	}
	if photo.Kind != "" || photo.pinned != 0 || !strings.Contains(photo.text, "Forever Aloe Vera Gel") {
		t.Fatalf("photo candidate %+v", photo)
	}
}

func TestRankByFitTicksOnePinnedClipApartFromPictures(t *testing.T) {
	out := AssetCandidates{Candidates: []AssetCandidate{
		{URL: "https://a/1.jpg", Source: AssetFromOffering},
		{URL: "https://a/c.mp4", Source: AssetFromFLPPool, Kind: "clip", pinned: poolPinnedFit},
		{URL: "https://a/c2.mp4", Source: AssetFromFLPPool, Kind: "clip", pinned: poolPinnedFit},
		{URL: "https://a/2.jpg", Source: AssetFromWebsite, text: "aloe berry nectar glass"},
	}}
	rankByFit(&out, offeringTerms("Aloe Berry Nectar"), assetRules{Max: 10, Preselect: 2}, "Aloe Berry Nectar")
	var pics, clips int
	for _, c := range out.Candidates {
		if c.Preselected && c.Kind == "clip" {
			clips++
		} else if c.Preselected {
			pics++
		}
	}
	if clips != 1 || pics != 2 {
		t.Fatalf("ticked %d pictures and %d clips: %+v", pics, clips, out.Candidates)
	}
}

func TestPoolRemixesPutTheProductsStyleFirstAndTickIt(t *testing.T) {
	got := poolRemixes([]ResourcePool{testPool()}, map[string]any{"name": "Forever Aloe Vera Gel"})
	if len(got) != 2 || got[0].ID != "ai-style" || !got[0].Fits || !got[0].Preselected || got[1].Preselected {
		t.Fatalf("got %+v", got)
	}
	if none := poolRemixes([]ResourcePool{testPool()}, map[string]any{"name": "Something else"}); len(none) != 2 || none[0].Preselected {
		t.Fatalf("nothing fits, nothing ticked: %+v", none)
	}
}

func TestPoolFootageDescribesAStoredClipWithItsMoments(t *testing.T) {
	p := testPool()
	fi, ok := p.footageFor("https://PUB.example.com/marketflow/x/pool-videos/nectar.mp4")
	if !ok || fi.Name != "Nectar pour" || fi.Seconds != 24.1 || len(fi.Scenes) != 1 || fi.Scenes[0].Label != "bottle and glass" {
		t.Fatalf("got %+v %v", fi, ok)
	}
	if _, ok := p.footageFor("https://pub.example.com/marketflow/x/pool-images/gel.jpg"); ok {
		t.Fatal("a photo is not footage")
	}
	if got := describeFootage(context.Background(), uuid.Nil, []string{"https://pub.example.com/marketflow/x/pool-videos/nectar.mp4"},
		[]FootageDescriber{func(_ context.Context, _ uuid.UUID, u string) (FootageInfo, bool) { return p.footageFor(u) }}); len(got) != 1 || got[0].Index != 1 {
		t.Fatalf("describer chain: %+v", got)
	}
}
