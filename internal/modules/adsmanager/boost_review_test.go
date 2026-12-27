package adsmanager

import (
	"context"
	"testing"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// The budget and adults tips (the local tip needs Meta and is covered by the city search test).
func TestReviewTipsBudgetAndAdults(t *testing.T) {
	h := &Handler{}
	ctx := context.Background()
	tips := h.reviewTips(ctx, [16]byte{}, ReviewInput{Objective: "leads", AgeMin: 13, Days: 3, Budget: 900, Currency: "KES"})
	codes := map[string]Tip{}
	for _, tp := range tips {
		codes[tp.Code] = tp
	}
	if b, ok := codes["budget"]; !ok || b.Apply["budget"] != int64(1950) {
		t.Fatalf("a leads boost at KES 300 a day gets the learning budget (650 x 3): %+v", codes)
	}
	if a, ok := codes["adults"]; !ok || a.Apply["age_min"] != 18 {
		t.Fatalf("a lead form starts at 18: %+v", codes)
	}
	if got := h.reviewTips(ctx, [16]byte{}, ReviewInput{Objective: "leads", AgeMin: 18, Days: 3, Budget: 3000, Currency: "KES"}); len(got) != 0 {
		t.Fatalf("a well set boost gets no tips: %+v", got)
	}
}

func TestCopyTipsFold(t *testing.T) {
	long := "Is your child glued to a screen? Tech Explorers is an 8-week, in-person class for kids aged 6 to 10 where they learn computers, art and coding games."
	codes := map[string]bool{}
	for _, tp := range copyTips(long+"\n\nSmall classes.", "Kisumu") {
		codes[tp.Code] = true
	}
	if !codes["fold"] || !codes["place"] {
		t.Fatalf("a long first line without the place gets both tips: %v", codes)
	}
	if got := copyTips("Kids 6 to 10 in Kisumu: learn to code in 8 weeks.\n\nMore details here.", "Kisumu"); len(got) != 0 {
		t.Fatalf("a short opening with the place passes: %+v", got)
	}
}

// Meta lists a longer name first at times; the business's own city wins, else the first result.
func TestBestCity(t *testing.T) {
	found := []meta.GeoCity{{Key: "1", Name: "Kisumu East"}, {Key: "2", Name: "Kisumu"}}
	if got := bestCity(found, " kisumu "); got.Key != "2" {
		t.Fatalf("the city's own name wins: %+v", got)
	}
	if got := bestCity(found, "Kisumu City"); got.Key != "1" {
		t.Fatalf("no exact name takes the first: %+v", got)
	}
}

// A handler without Meta or a business city never guesses an area.
func TestLocalCityNeedsACity(t *testing.T) {
	for _, city := range []string{"", "Kisumu"} {
		if c, ok := (&Handler{}).localCity(context.Background(), [16]byte{}, city, "", "KE"); ok {
			t.Fatalf("city %q without Meta: %+v", city, c)
		}
	}
}
