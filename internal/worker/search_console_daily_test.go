package worker

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

func TestPublicPageOf(t *testing.T) {
	cases := map[string][2]string{
		"https://marketflow.codevertexafrica.com/p/jane":          {"p", "jane"},
		"https://marketflow.codevertexafrica.com/f/aloe%20offer/": {"f", "aloe offer"},
		"https://marketflow.codevertexafrica.com/book/jane":       {"", ""},
		"https://marketflow.codevertexafrica.com/":                {"", ""},
		"https://marketflow.codevertexafrica.com/p/jane/extra":    {"", ""},
	}
	for in, want := range cases {
		k, s := PublicPageOf(in)
		if k != want[0] || s != want[1] {
			t.Errorf("%s: got (%q,%q) want %v", in, k, s, want)
		}
	}
}

func TestCoversHost(t *testing.T) {
	host := "marketflow.codevertexafrica.com"
	if !coversHost("sc-domain:codevertexafrica.com", host) || !coversHost("https://marketflow.codevertexafrica.com/", host) {
		t.Fatal("a covering property was missed")
	}
	if coversHost("sc-domain:hadiafrica.com", host) || coversHost("https://codevertexafrica.com/", host) || coversHost("sc-domain:x.com", "") {
		t.Fatal("a property that does not cover the host was taken")
	}
}

// A query reaching two pages is summed once, keeps its busiest page and a weighted position; the
// list is ordered by impressions and cut at n.
func TestTopSearchTerms(t *testing.T) {
	rows := []google.SCRow{
		{Keys: []string{"aloe gel", "https://a/p/x"}, Clicks: 2, Impressions: 100, Position: 4},
		{Keys: []string{"aloe gel", "https://a/f/y"}, Clicks: 1, Impressions: 300, Position: 8},
		{Keys: []string{"forever kenya", "https://a/p/x"}, Clicks: 5, Impressions: 50, Position: 2},
		{Keys: []string{"", "https://a/p/x"}, Impressions: 999},
		{Keys: []string{"rare", "https://a/p/x"}, Impressions: 1},
	}
	got := TopSearchTerms(rows, 2)
	if len(got) != 2 || got[0].Query != "aloe gel" || got[1].Query != "forever kenya" {
		t.Fatalf("%+v", got)
	}
	a := got[0]
	if a.Impressions != 400 || a.Clicks != 3 || a.Page != "https://a/f/y" || a.Position != 7 || a.CTR != 3.0/400 {
		t.Fatalf("aloe gel %+v", a)
	}
}
