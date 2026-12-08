package adsmanager

import (
	"context"
	"testing"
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
