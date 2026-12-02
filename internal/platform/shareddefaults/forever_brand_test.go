package shareddefaults

import (
	"slices"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestCodeBrandLoadsWithinLimits(t *testing.T) {
	b := codeBrand()
	if b.Positioning == "" || b.Voice == "" || len(b.Audience) == 0 || len(b.Offers) == 0 || len(b.Competitors) == 0 || b.MarketResearch == "" {
		t.Fatalf("code brief is incomplete: %+v", b)
	}
	if len(b.Positioning) > brandTextLen || len(b.Voice) > brandTextLen {
		t.Fatal("text over the brand context limit")
	}
	for _, l := range [][]string{b.Audience, b.Offers, b.Proof, b.Objections, b.VoiceExamples} {
		if len(l) > brandListLen {
			t.Fatal("list over the limit")
		}
		for _, s := range l {
			if len(s) > brandItemLen {
				t.Fatalf("item over the limit: %q", s)
			}
		}
	}
}

func TestOverlayBrandKeepsCodeOnBadOrEmptyRow(t *testing.T) {
	base := codeBrand()
	if got := overlayBrand(base, "not json"); got.Positioning != base.Positioning {
		t.Fatal("a bad row changed the brief")
	}
	got := overlayBrand(base, `{"positioning":"New line","audience":[],"competitors":[{"name":"X","domain":"x.com"}]}`)
	if got.Positioning != "New line" || len(got.Audience) != len(base.Audience) || len(got.Competitors) != 1 {
		t.Fatalf("overlay: %+v", got)
	}
}

func TestMergeBrandFieldByField(t *testing.T) {
	b := ForeverBrand()
	ten := &ent.Tenant{BusinessType: "flp"}
	stored := map[string]any{
		"positioning": DefaultFBOBio, // the old onboarding copy
		"voice":       "My own voice",
		"offers":      []any{"Aloe Vera Gel", "Arctic Sea", "Forever Kids", "Avocado Soap", "Bright Toothgel", "Forever Deodorant", "Aloe Lips"},
		"audience":    []any{},
	}
	merged, inherited := MergeBrand(ten, stored)
	if merged["positioning"] != b.Positioning || merged["voice"] != "My own voice" {
		t.Fatalf("merged: %v", merged)
	}
	for _, f := range []string{"positioning", "offers", "audience", "proof"} {
		if !slices.Contains(inherited, f) {
			t.Errorf("%s should be inherited: %v", f, inherited)
		}
	}
	if slices.Contains(inherited, "voice") {
		t.Error("the tenant's own voice is not inherited")
	}
	if _, inh := MergeBrand(&ent.Tenant{BusinessType: "generic"}, stored); inh != nil {
		t.Fatal("only Forever tenants inherit")
	}
}

func TestStripBrandKeepsOwnValues(t *testing.T) {
	b := ForeverBrand()
	ten := &ent.Tenant{BusinessType: "FLP"}
	patch := map[string]any{"positioning": b.Positioning, "voice": "Mine", "proof": toAny(b.Proof)}
	stripped := StripBrand(ten, patch)
	if patch["positioning"] != "" || patch["voice"] != "Mine" || len(patch["proof"].([]any)) != 0 {
		t.Fatalf("patch: %v", patch)
	}
	if len(stripped) != 2 {
		t.Fatalf("stripped: %v", stripped)
	}
	// Idempotent: nothing left to strip.
	if again := StripBrand(ten, patch); len(again) != 0 {
		t.Fatalf("second strip changed %v", again)
	}
}

func TestSharedCompetitorsOnlyWhenOwnEmpty(t *testing.T) {
	ten := &ent.Tenant{BusinessType: "flp"}
	if len(SharedCompetitors(ten, nil)) == 0 {
		t.Fatal("an empty list inherits the shared competitors")
	}
	if SharedCompetitors(ten, []string{"Mine"}) != nil || SharedCompetitors(&ent.Tenant{BusinessType: "generic"}, nil) != nil {
		t.Fatal("own list or another business type inherits nothing")
	}
}

func toAny(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}
