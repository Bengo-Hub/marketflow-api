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
