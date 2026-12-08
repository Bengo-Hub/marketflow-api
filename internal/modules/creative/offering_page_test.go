package creative

import "testing"

func TestBestOfferingPage(t *testing.T) {
	list := []Offering{
		{Name: "Tech Explorers: kids coding course 6 to 10", URL: "https://example.com/digitika?category=kids#courses"},
		{Name: "Python bootcamp for adults", URL: "https://example.com/python"},
		{Name: "POS system", URL: "https://example.com/pos"},
	}
	if got := BestOfferingPage("Digitika Kids & Teens 6-10 coding course", list); got != "https://example.com/digitika?category=kids#courses" {
		t.Fatalf("the kids course matches: %q", got)
	}
	if got := BestOfferingPage("Holiday offer", list); got != "" {
		t.Fatalf("no clear match: %q", got)
	}
	tied := []Offering{{Name: "kids coding A", URL: "https://a.example"}, {Name: "kids coding B", URL: "https://b.example"}}
	if got := BestOfferingPage("kids coding", tied); got != "" {
		t.Fatalf("a tie is not guessed: %q", got)
	}
}
