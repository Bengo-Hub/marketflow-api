package worker

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestCapReplyEndsTheThirdAnswer(t *testing.T) {
	wa := "0712345678"
	tn := &ent.Tenant{Name: "Urban Loft", Slug: "urban-loft", WhatsappNumber: &wa,
		Metadata: map[string]any{"contact_email": "hello@example.com"}}

	if got, off := capReply("Sure, we deliver.", 2, "contacted", tn); off || got != "Sure, we deliver." {
		t.Fatalf("second answer changed: %q %v", got, off)
	}
	got, off := capReply("Sure, we deliver.", 3, "contacted", tn)
	if !off {
		t.Fatal("third answer must hand the lead to the team")
	}
	for _, want := range []string{"Sure, we deliver.", "/book/urban-loft", "0712345678", "hello@example.com", "Urban Loft team"} {
		if !strings.Contains(got, want) {
			t.Fatalf("closing reply %q lacks %q", got, want)
		}
	}
	if got, off := capReply("Great, see you then.", 3, "qualified", tn); !off || strings.Contains(got, "/book/") {
		t.Fatalf("a qualified lead gets no sales close: %q %v", got, off)
	}
}

func TestClosingLineWithoutContacts(t *testing.T) {
	got := closingLine(&ent.Tenant{Name: "X", Slug: "x"})
	if !strings.Contains(got, "/book/x") || strings.Contains(got, " on ") {
		t.Fatalf("got %q", got)
	}
}
