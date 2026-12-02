package knowledge

import "testing"

func TestFLPMarketEntries(t *testing.T) {
	entries, err := FLPMarketEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no market research entries")
	}
	for _, e := range entries {
		if e.Category != "custom" || e.Metadata["business_type"] != "flp" || e.Metadata["internal"] != true {
			t.Fatalf("entry %q: %+v", e.Title, e)
		}
	}
	found := false
	for _, s := range SeedSets() {
		if s.SourceKind == SourceKindFLPMarketSeed {
			found = true
		}
	}
	if !found {
		t.Fatal("flp_market_seed is not a seed set")
	}
}
