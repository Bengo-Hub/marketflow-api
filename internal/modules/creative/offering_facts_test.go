package creative

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestBriefFacts(t *testing.T) {
	b := &ent.CreativeBrief{Title: "Digitika Kids & Teens ad", Offering: map[string]any{
		"name": "Tech Explorers: Digital Creativity & Coding (Ages 6-10)", "price": float64(8000),
		"description": "8 weeks. In-person (Kisumu). Kids aged 6-10 learn to code.",
	}}
	got := briefFacts(b)
	for _, want := range []string{"Offering: Tech Explorers", "Price: KES 8,000", "8 weeks"} {
		if !strings.Contains(got, want) {
			t.Fatalf("facts %q miss %q", got, want)
		}
	}
	if briefFacts(nil) != "" || briefFacts(&ent.CreativeBrief{}) != "" {
		t.Fatal("no offering must give no facts")
	}
	if briefFacts(&ent.CreativeBrief{Title: "Shea lotion"}) != "Offering: Shea lotion" {
		t.Fatal("the title stands in for a missing name")
	}
}
