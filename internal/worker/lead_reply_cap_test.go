package worker

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
)

func TestCapReplyEndsTheThirdAnswer(t *testing.T) {
	wa := "0712345678"
	tn := &ent.Tenant{Name: "Urban Loft", Slug: "urban-loft", WhatsappNumber: &wa,
		Metadata: map[string]any{"contact_email": "hello@example.com"}}

	if got, off := capReply("Sure, we deliver.", 2, 3, "contacted", tn, closeInfo{}); off || got != "Sure, we deliver." {
		t.Fatalf("second answer changed: %q %v", got, off)
	}
	got, off := capReply("Sure, we deliver.", 3, 3, "contacted", tn, closeInfo{})
	if !off {
		t.Fatal("third answer must hand the lead to the team")
	}
	for _, want := range []string{"Sure, we deliver.", "/book/urban-loft", "0712345678", "hello@example.com", "Urban Loft team"} {
		if !strings.Contains(got, want) {
			t.Fatalf("closing reply %q lacks %q", got, want)
		}
	}
	if got, off := capReply("Great, see you then.", 3, 3, "qualified", tn, closeInfo{}); !off || strings.Contains(got, "/book/") {
		t.Fatalf("a qualified lead gets no sales close: %q %v", got, off)
	}
	// A business that allows 5 answers is not closed at the third.
	if _, off := capReply("Yes.", 3, 5, "contacted", tn, closeInfo{}); off {
		t.Fatal("cap 5: the third answer must not close")
	}
}

func TestClosingLineWithoutContacts(t *testing.T) {
	got := closingLine(&ent.Tenant{Name: "X", Slug: "x"}, closeInfo{})
	if !strings.Contains(got, "/book/x") || strings.Contains(got, " on ") {
		t.Fatalf("got %q", got)
	}
}

// The close block (Vera sales brief, 9 December 2026): the offer page unless it was sent already,
// the business's own sales line first, directions and the map.
func TestClosingLineSalesBlock(t *testing.T) {
	wa := "254712345678"
	tn := &ent.Tenant{Name: "Digitika", Slug: "codevertex", WhatsappNumber: &wa}
	offer := "https://codevertexafrica.com/digitika?category=kids#courses"
	ci := closeInfo{OfferLink: offer, Phone: "+254 700 000 111", Email: "sales@example.com",
		MapsURL: "https://maps.example.com/x", Directions: "Pioneer House, 3rd floor, Kisumu"}
	got := closingLine(tn, ci)
	for _, want := range []string{offer, "+254700000111", "+254712345678", "sales@example.com", "Pioneer House", "https://maps.example.com/x"} {
		if !strings.Contains(got, want) {
			t.Fatalf("close block lacks %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "+254700000111") > strings.Index(got, "+254712345678") {
		t.Fatal("the sales line comes before the WhatsApp number")
	}
	ci.Sent = []string{offer}
	if strings.Contains(closingLine(tn, ci), offer) {
		t.Fatal("an offer page already sent is not sent again")
	}
}

func TestLeadSource(t *testing.T) {
	if s := leadSource(&ent.Lead{Metadata: map[string]any{"meta_form_id": "1"}}); !strings.Contains(s, "lead form") {
		t.Fatalf("got %q", s)
	}
	if s := leadSource(&ent.Lead{Source: "website_form"}); !strings.Contains(s, "website") {
		t.Fatalf("got %q", s)
	}
}

// Codevertex set no sales.* values: the close block reads auth-api's profile and the website.
func TestFillCloseFromFacts(t *testing.T) {
	ci := closeInfo{Email: "own@example.com"}
	fillCloseFromFacts(&ci, marketingos.BusinessFacts{Phone: "+254 743 793 901", Email: "info@example.com",
		Address: "Pioneer House, Oginga-Odinga Road, Kisumu CBD, Kenya"})
	if ci.Phone != "+254 743 793 901" || ci.Email != "own@example.com" || !strings.Contains(ci.Directions, "Pioneer House") {
		t.Fatalf("got %+v", ci)
	}
	if !strings.HasPrefix(ci.MapsURL, "https://www.google.com/maps/search/?api=1&query=Pioneer+House") {
		t.Fatalf("map link %q", ci.MapsURL)
	}
	set := closeInfo{MapsURL: "https://maps.example.com/x"}
	fillCloseFromFacts(&set, marketingos.BusinessFacts{Address: "Somewhere"})
	if set.MapsURL != "https://maps.example.com/x" {
		t.Fatal("a map link the business set is kept")
	}
	sales := closeInfo{}
	fillCloseFromFacts(&sales, marketingos.BusinessFacts{Email: "info@example.com", SalesEmail: "sales@example.com"})
	if sales.Email != "sales@example.com" {
		t.Fatalf("the sales mailbox comes before the contact email, got %q", sales.Email)
	}
}

func TestEmailList(t *testing.T) {
	got := emailList("sales@example.com, Bad Address; info@example.com SALES@example.com")
	if len(got) != 2 || got[0] != "sales@example.com" || got[1] != "info@example.com" {
		t.Fatalf("got %v", got)
	}
	if len(emailList("")) != 0 {
		t.Fatal("empty")
	}
}
