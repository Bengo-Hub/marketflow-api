package marketingos

import (
	"slices"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

func TestEffectiveContextForeverInherits(t *testing.T) {
	ten := &ent.Tenant{BusinessType: "flp", Metadata: map[string]any{MetadataKey: map[string]any{"voice": "Mine"}}}
	got := EffectiveContext(ten)
	b := shareddefaults.ForeverBrand()
	if got["positioning"] != b.Positioning || got["voice"] != "Mine" || got["market_research"] != b.MarketResearch {
		t.Fatalf("effective: %v", got)
	}
	plain := EffectiveContext(&ent.Tenant{BusinessType: "generic", Metadata: map[string]any{}})
	if _, ok := plain["positioning"]; ok {
		t.Fatal("a generic tenant inherits nothing")
	}
}

func TestEffectiveMetaSharedCompetitors(t *testing.T) {
	ten := &ent.Tenant{BusinessType: "flp", Metadata: map[string]any{CompetitorDomainsKey: map[string]any{"Herbalife": "mine.example"}}}
	meta := EffectiveMeta(ten)
	names := readStrings(meta, CompetitorsKey)
	if len(names) == 0 {
		t.Fatal("no shared competitors")
	}
	if d := meta[CompetitorDomainsKey].(map[string]any); slices.Contains(names, "Herbalife") && d["Herbalife"] != "mine.example" {
		t.Fatal("the owner's confirmed domain was replaced")
	}
	own := &ent.Tenant{BusinessType: "flp", Metadata: map[string]any{CompetitorsKey: []any{"Local Aloe"}}}
	if got := readStrings(EffectiveMeta(own), CompetitorsKey); len(got) != 1 || got[0] != "Local Aloe" {
		t.Fatalf("own list replaced: %v", got)
	}
	if _, ok := ten.Metadata[CompetitorsKey]; ok {
		t.Fatal("the stored row changed")
	}
}

func TestOfferingsFallbackForForever(t *testing.T) {
	ten := &ent.Tenant{BusinessType: "flp", Metadata: map[string]any{}}
	got := mergeOfferings(ten, nil)
	if len(got) == 0 || got[0] != shareddefaults.DefaultFLPOfferings[0].Name {
		t.Fatalf("offerings: %v", got)
	}
	if own := mergeOfferings(ten, []string{"My bundle"}); len(own) != 1 || own[0] != "My bundle" {
		t.Fatalf("own offerings replaced: %v", own)
	}
	if none := mergeOfferings(&ent.Tenant{BusinessType: "generic"}, nil); len(none) != 0 {
		t.Fatalf("a generic tenant got %v", none)
	}
}

func TestForeverFixupIdempotent(t *testing.T) {
	ten := &ent.Tenant{BusinessType: "flp", Metadata: map[string]any{MetadataKey: map[string]any{
		"positioning": shareddefaults.DefaultFBOBio,
		"voice":       "Mine",
	}}}
	clean, dirty := withoutForeverCopies(ten)
	if !dirty || clean["positioning"] != "" || clean["voice"] != "Mine" {
		t.Fatalf("first run: %v %v", dirty, clean)
	}
	ten.Metadata[MetadataKey] = clean
	if _, again := withoutForeverCopies(ten); again {
		t.Fatal("second run changed the row")
	}
	if _, d := withoutForeverCopies(&ent.Tenant{BusinessType: "generic", Metadata: map[string]any{MetadataKey: map[string]any{"positioning": shareddefaults.DefaultFBOBio}}}); d {
		t.Fatal("a generic tenant was changed")
	}
}
