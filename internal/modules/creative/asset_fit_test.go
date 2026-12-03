package creative

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// A course ad ticks only pictures that show the course (owner, 2026-12-03): dashboard screenshots,
// a road at night and a site crew stay offered but are not ticked, and fitting ones come first.
func TestAssembleForRanksByOfferingFit(t *testing.T) {
	reads := pageReads{Website: []brandimages.Pick{
		{URL: "https://site.example.com/images/erp-dashboard.png", Page: "https://site.example.com/", Alt: "ERP dashboard"},
		{URL: "https://site.example.com/images/road-night.jpg", Page: "https://site.example.com/projects", Alt: "Weighbridge at night"},
		{URL: "https://site.example.com/_next/image?url=%2Fimages%2Fcourses%2Fkids-scratch.jpg&w=1200", Page: "https://site.example.com/digitika"},
		{URL: "https://site.example.com/images/crew.jpg", Page: "https://site.example.com/projects", Alt: "Site crew in safety vests"},
		{URL: "https://site.example.com/images/class.jpg", Page: "https://site.example.com/digitika", Alt: "Children learning on laptops"},
	}}
	rules := defaultAssetRules
	got := assembleFor(nil, reads, nil, rules, signAll, "Tech Explorers: Digital Creativity & Coding (Ages 6-10)",
		"Kids aged 6-10 learn to use computers safely and code their first games in ScratchJr and Scratch.")
	if len(got.Candidates) != 5 {
		t.Fatalf("all pictures stay offered: %+v", got.Candidates)
	}
	first := map[string]bool{got.Candidates[0].URL: true, got.Candidates[1].URL: true}
	if !first[reads.Website[2].URL] || !first[reads.Website[4].URL] {
		t.Fatalf("fitting pictures not first: %+v", got.Candidates)
	}
	for i, c := range got.Candidates {
		if c.Preselected != (i < 2) || c.Fits != (i < 2) {
			t.Fatalf("candidate %d %s fits=%v preselected=%v", i, c.URL, c.Fits, c.Preselected)
		}
	}
	if len(got.Notes) != 0 {
		t.Fatalf("unexpected note: %v", got.Notes)
	}
}

// The offering's own photos always fit and are ticked; when nothing else fits a note says so.
func TestAssembleForNothingFitsNote(t *testing.T) {
	reads := pageReads{Website: []brandimages.Pick{{URL: "https://site.example.com/a.jpg", Alt: "Office building"}}}
	got := assembleFor(nil, reads, nil, defaultAssetRules, signAll, "Aloe Vera Gel", "A drink.")
	if got.Candidates[0].Preselected || len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "Aloe Vera Gel") {
		t.Fatalf("nothing fits: %+v notes %v", got.Candidates, got.Notes)
	}
	got = assembleFor([]string{"https://inv.example.com/gel.jpg"}, reads, nil, defaultAssetRules, signAll, "Aloe Vera Gel", "A drink.")
	if !got.Candidates[0].Preselected || !got.Candidates[0].Fits || len(got.Notes) != 0 {
		t.Fatalf("offering photo: %+v notes %v", got.Candidates, got.Notes)
	}
}

func TestFitStemAndSynonyms(t *testing.T) {
	terms := offeringTerms("Coding for kids with computers")
	if fitScore(terms, "children at a computer lab") < 2 {
		t.Fatalf("synonyms and stems: %v", terms)
	}
	if fitScore(terms, "weighbridge at night") != 0 {
		t.Fatal("unrelated picture fits")
	}
}
