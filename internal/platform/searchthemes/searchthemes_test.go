package searchthemes

import (
	"slices"
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// codevertex is the business behind the themes of 1 Dec 2026 ("books near me", "truload kenya",
// "student login"), with what the new rules have to work from.
func codevertex() Input {
	return Input{Name: "Codevertex", City: "Kisumu", CountryCode: "KE", MinMonthly: 10, Offers: []Offer{
		{Name: "TruLoad", URL: "https://truload.codevertexafrica.com",
			Description: "All-in-one axle-load management platform: mobile portable weighing, static multideck bridges, KURA enforcement, and commercial weight tickets.",
			Terms:       []string{"weighbridge software", "axle load management"}, Avoid: []string{"books", "library"},
			AI: []string{"portable axle weighing scales", "truck weighing system", "truload"},
			Ideas: []google.KeywordIdea{{Text: "truload", Monthly: 0}, {Text: "weighbridge software", Monthly: 90}, {Text: "weighbridge", Monthly: 1900},
				{Text: "truck weighing system", Monthly: 140}, {Text: "portable axle weighing scales", Monthly: 0}, {Text: "car hire kisumu", Monthly: 5000}}},
		{Name: "Books", URL: "https://books.codevertexafrica.com",
			Description: "Integrated invoicing, M-Pesa and Paystack payment gateways, financial reconciliation, project tracking, and collaborative team workflows.",
			Avoid:       []string{"books", "book", "library", "bookkeeping"},
			AI:          []string{"accounting software", "invoicing software", "books software", "m-pesa reconciliation"},
			Ideas: []google.KeywordIdea{{Text: "books", Monthly: 40000}, {Text: "accounting software", Monthly: 2400}, {Text: "invoicing software", Monthly: 320},
				{Text: "online invoicing", Monthly: 110}, {Text: "story books for kids", Monthly: 8000}}},
		{Name: "POS System", Description: "Offline-capable point-of-sale for retail, hospitality, and QSR with M-Pesa.", NearMe: true,
			Ideas: []google.KeywordIdea{{Text: "pos system", Monthly: 3600}}},
	}}
}

func TestCandidatesSpeakTheBuyersWords(t *testing.T) {
	in := codevertex()
	cands := Candidates(in)
	for _, bad := range []string{"books", "books kenya", "books near me", "books software", "truload", "truload kenya", "story books for kids",
		"car hire kisumu", "portable axle weighing scales", "weighbridge software near me"} {
		if slices.Contains(cands, bad) {
			t.Errorf("%q must not be a theme (all %v)", bad, cands)
		}
	}
	for _, good := range []string{"weighbridge software", "axle load management", "weighbridge", "truck weighing system", "accounting software",
		"invoicing software", "pos system", "pos system near me", "weighbridge software kenya", "accounting software kisumu", "codevertex"} {
		if !slices.Contains(cands, good) {
			t.Errorf("%q should be a theme (all %v)", good, cands)
		}
	}
	// Every offering is covered before a second theme of any; config terms lead TruLoad's.
	if len(cands) < 3 || cands[0] != "weighbridge software" || cands[1] != "accounting software" || cands[2] != "pos system" {
		t.Fatalf("first themes %v", cands[:min(3, len(cands))])
	}
}

func TestDescriptive(t *testing.T) {
	for name, ok := range map[string]bool{"Data Analytics with Python": false, "Python data analysis": true, "TruLoad": false, "Books": false} {
		if Descriptive(name, "Master data wrangling and statistical analysis with Python") != ok {
			t.Errorf("Descriptive(%q) != %v", name, ok)
		}
	}
}

func TestUnwantedOnlyWhatTheRulesWouldNeverWrite(t *testing.T) {
	in := codevertex()
	for theme, want := range map[string]bool{"books near me": true, "truload kisumu": true, "student login": true, "pricing": true,
		"careers": true, "weighbridge software": false, "accounting software kenya": false, "pos system kisumu": false, "codevertex": false,
		"book keeping": true /* every offering that it could be about avoids "book" */, "invoicing": false} {
		if Unwanted(theme, in) != want {
			t.Errorf("Unwanted(%q) != %v", theme, want)
		}
	}
	// A tenant-wide avoid word goes everywhere.
	in.Avoid = []string{"invoicing"}
	if !Unwanted("invoicing software", in) {
		t.Error("a tenant avoid word must take the theme out")
	}
}

func TestPick(t *testing.T) {
	cands := []string{"school erp", "best pos system", "school erp nairobi", "visit https://x.test", "fees management software"}
	picked := Pick(cands, map[string]bool{"school erp": true}, 50)
	joined := strings.Join(picked, "|")
	if joined != "school erp nairobi|fees management software" {
		t.Fatalf("picked %v (held, risky and refused themes are left out)", picked)
	}
	if n := len(Pick(cands, nil, 2)); n != 2 {
		t.Fatalf("need 2 gave %d", n)
	}
}

func TestSeedsLeadWithTheName(t *testing.T) {
	s := Seeds(Offer{Name: "TruLoad", Terms: []string{"Weighbridge software"}, AI: []string{"weighbridge software", "best scales"}})
	if strings.Join(s, "|") != "truload|weighbridge software" {
		t.Fatalf("seeds %v", s)
	}
}

// A business with several lines: what is about the children's classes is not about the till system.
func TestAbout(t *testing.T) {
	const kids = "Digitika Kids & Teens coding and robotics holiday classes with safe AI marketflow example /f/digitika-kids-teens-6-10-a9dd6b"
	const pos = "Codevertex Software Campaign: POS system for shops and restaurants"
	for _, c := range []struct {
		phrase, text string
		want         bool
	}{
		{"Digitika Kids & Teens 6-10", kids, true},
		{"Holiday class", kids, true},
		{"POS System", kids, false},
		{"Forever C9 Combo", kids, false},
		{"AI Fundamentals", kids, false},
		{"POS System", pos, true},
		{"Codevertex POS", pos, true},
		{"Digitika Kids & Teens", pos, false},
		{"Codevertex", pos, false}, // the seller's name alone says nothing
		{"Our services", pos, false},
		{"Shoe boxes and glass", "A glass shoe box", true},
		{"Birthday parties", "a party on your birthday", true},
	} {
		if got := About(c.phrase, c.text, "Codevertex Africa"); got != c.want {
			t.Errorf("About(%q, %q) = %v", c.phrase, c.text, got)
		}
	}
}

func TestSafe(t *testing.T) {
	for theme, ok := range map[string]bool{"school erp kenya": true, "free trial software": false, "guaranteed results": false,
		"crypto wallet": false, "a&b plumbing": true, "bad_theme": false} {
		if Safe(theme) != ok {
			t.Errorf("Safe(%q) != %v", theme, ok)
		}
	}
}
