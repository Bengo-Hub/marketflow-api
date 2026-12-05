package creative

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func testSharedPool() ResourcePool {
	p := SharedPool(context.Background(), nil)
	p.Files = map[string]PoolFile{
		"mpesa-hands-phone": {URL: "https://cdn.example.com/pool/mpesa-hands-phone-abc.jpg"},
	}
	return p
}

func TestSharedPoolShipsThePaymentPictures(t *testing.T) {
	p := SharedPool(context.Background(), nil)
	if p.Name != SharedPoolName || p.Source != AssetFromSharedPool || len(p.Items) < 2 {
		t.Fatalf("pool = %+v", p)
	}
	for _, it := range p.Items {
		if !it.uses(PoolUsePayRef) || len(it.Match) == 0 || it.isClip() {
			t.Fatalf("item %s: a payment picture with match words", it.ID)
		}
	}
	// Only stored files are used, and only for a script about paying.
	pool := testSharedPool()
	if got := payRefs(pool, "A bride wraps a gift"); len(got) != 0 {
		t.Fatalf("no payment words, no payment picture: %+v", got)
	}
	got := payRefs(pool, "Pay with M-Pesa at the counter")
	if len(got) != 1 || got[0].ID != "mpesa-hands-phone" {
		t.Fatalf("refs = %+v", got)
	}
	photos, info := withPayRefs(pool, "Lipa na M-Pesa", []string{"https://x/gift.jpg"}, []photoInfo{{}})
	if len(photos) != 2 || !info[1].Pay || !info[1].Library || info[1].Caption == "" {
		t.Fatalf("photos %v info %+v", photos, info)
	}
	// The picker offers a shared item only for an offering about paying.
	if c := poolCandidatesOf(pool, map[string]any{"name": "Wedding gift hampers"}); len(c) != 0 {
		t.Fatalf("candidates = %+v", c)
	}
	if c := poolCandidatesOf(pool, map[string]any{"name": "Lipa na M-Pesa till setup"}); len(c) != 1 {
		t.Fatalf("candidates = %+v", c)
	}
}

func TestScriptWordsReadsBRollOnly(t *testing.T) {
	v := &ent.CreativeVersion{Copy: map[string]any{"script": map[string]any{"scenes": []any{
		map[string]any{"id": "s1", "shot": "presenter", "voiceover": "Pay with M-Pesa"},
		map[string]any{"id": "s2", "shot": "b_roll", "visual": "A couple in a matatu", "voiceover": "Lipa na M-Pesa"},
	}}}}
	w := scriptWords(v)
	if !strings.Contains(w, "Lipa na M-Pesa") || strings.Contains(w, "Pay with M-Pesa") {
		t.Fatalf("words = %q", w)
	}
}

func TestApplyChangeAsset(t *testing.T) {
	tenant := uuid.New()
	base := func() (map[string]any, VideoScript) {
		return map[string]any{"photo_urls": []any{"https://x/1.jpg"}, metaBrandImageKeys: []any{"k1"}},
			VideoScript{Scenes: []ScriptScene{{ID: "s1", Shot: "b_roll", Asset: 2, Visual: "A shop"}, {ID: "s2", Shot: "b_roll", Visual: "A couple in a matatu"}}}
	}
	// A public picture becomes a real scene drawn from it; the brand picture's number moves up.
	meta, script := base()
	if err := applyChangeAsset(meta, &script, 1, tenant, SceneChangeInput{AssetURL: "https://pool/gift.jpg"}, testSharedPool()); err != nil {
		t.Fatal(err)
	}
	if script.Scenes[1].Shot != "product_scene" || script.Scenes[1].Asset != 2 || script.Scenes[0].Asset != 3 || len(strs(meta["photo_urls"])) != 2 {
		t.Fatalf("script %+v meta %v", script.Scenes, meta)
	}
	// A clip becomes the owner's footage.
	meta, script = base()
	if err := applyChangeAsset(meta, &script, 1, tenant, SceneChangeInput{AssetURL: "https://pool/c.mp4", AssetKind: "clip"}, testSharedPool()); err != nil {
		t.Fatal(err)
	}
	if script.Scenes[1].Shot != "owner_footage" || script.Scenes[1].Asset != 1 || len(strs(meta["footage_urls"])) != 1 {
		t.Fatalf("script %+v", script.Scenes)
	}
	// The shared payment picture leaves the lists alone: the paying scene step uses it.
	meta, script = base()
	if err := applyChangeAsset(meta, &script, 1, tenant, SceneChangeInput{AssetURL: "https://cdn.example.com/pool/mpesa-hands-phone-abc.jpg"}, testSharedPool()); err != nil {
		t.Fatal(err)
	}
	if script.Scenes[1].Shot != "b_roll" || !strings.Contains(script.Scenes[1].Visual, "mobile money") || len(strs(meta["photo_urls"])) != 1 {
		t.Fatalf("script %+v", script.Scenes)
	}
	meta, script = base()
	if err := applyChangeAsset(meta, &script, 1, tenant, SceneChangeInput{AssetURL: "ftp://x"}, testSharedPool()); err == nil {
		t.Fatal("a non-http link is refused")
	}
}

func TestChangeStage(t *testing.T) {
	for _, c := range []struct {
		v    ent.CreativeVersion
		want string
	}{
		{ent.CreativeVersion{Kind: KindVideoAd, Status: StatusReady}, ChangeStageVideo},
		{ent.CreativeVersion{Kind: KindVideoAd, Status: StatusApproved}, ChangeStageVideo},
		{ent.CreativeVersion{Kind: KindVideoAd, Status: StatusScriptReady, Metadata: map[string]any{"storyboard": map[string]any{"stills": []any{}}}}, ChangeStageStoryboard},
		{ent.CreativeVersion{Kind: KindVideoAd, Status: StatusScriptReady}, ""},
		{ent.CreativeVersion{Kind: KindVideoAd, Status: StatusRendering}, ""},
		{ent.CreativeVersion{Kind: "poster", Status: StatusReady}, ""},
	} {
		got, err := changeStage(&c.v)
		if got != c.want || (c.want == "") != (err != nil) {
			t.Fatalf("%s/%s: %q %v", c.v.Kind, c.v.Status, got, err)
		}
	}
}

func TestPreviousStillsOfASceneChangeVouchForTheOthers(t *testing.T) {
	meta := map[string]any{metaKeepUnchanged: true, metaChangeScene: "s2", "storyboard": map[string]any{"stills": []any{
		map[string]any{"scene_id": "s1", "source": "generated", "url": "https://x/s1.jpg", "prompt": "old prompt 1"},
		map[string]any{"scene_id": "s2", "source": "generated", "url": "https://x/s2.jpg", "prompt": "old prompt 2"},
		map[string]any{"scene_id": "s3", "source": "photo", "url": "https://x/p.jpg"},
	}}}
	got := previousStills(meta)
	if len(got) != 1 || got[0].SceneID != "s1" || got[0].Prompt != "" {
		t.Fatalf("stills = %+v", got)
	}
}

func TestSharedCandidatesOfferEveryStoredItem(t *testing.T) {
	got := sharedCandidates(testSharedPool())
	if len(got) != 1 || got[0].Source != AssetFromSharedPool || got[0].From == "" {
		t.Fatalf("shared = %+v", got)
	}
}
