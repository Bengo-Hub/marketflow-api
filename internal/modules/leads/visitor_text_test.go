package leads

import (
	"strings"
	"testing"
)

func TestVisitorTextKeepsTheVisitorsNewestTurns(t *testing.T) {
	msgs := []map[string]any{
		{"role": "user", "content": "To apply for an attachment"},
		{"role": "assistant", "content": "I'm Vera from Codevertex Africa."},
		{"role": "user", "content": "  "},
		{"role": "user", "content": "Can I get an attachment for 3 months starting on January"},
	}
	got := VisitorText(msgs)
	if got != "To apply for an attachment\nCan I get an attachment for 3 months starting on January" {
		t.Fatalf("visitor text = %q", got)
	}
	if PlatformLeadFilter().ChatKind(got) != NonLeadAttachment {
		t.Fatal("the chat that led to the form shows an applicant")
	}

	// Past the cap the oldest turns go, never the newest.
	long := []map[string]any{{"role": "user", "content": strings.Repeat("a", visitorTextChars)}, {"role": "user", "content": "newest"}}
	if VisitorText(long) != "newest" {
		t.Fatal("the newest turn is kept when the cap is reached")
	}
	if VisitorText(nil) != "" {
		t.Fatal("no messages, no text")
	}
}

// A Forever Living recruit says "interested in joining your team" in chat: that is a lead there.
// The job phrases are for form fields only; a chat job seeker is named by the applicant patterns.
func TestChatKindLeavesOutTheJobPhrases(t *testing.T) {
	f := PlatformLeadFilter()
	recruit := "Hi, I'm interested in joining your team, how do I start?"
	if k := f.ChatKind(recruit); k != "" {
		t.Fatalf("a recruit's chat is %q", k)
	}
	if k := f.NonLeadKind(CreateInput{Metadata: map[string]any{"message": recruit}}); k != NonLeadJob {
		t.Fatalf("a form message keeps the job phrases: %q", k)
	}
	if k := f.ChatKind("I am applying for the developer position"); k != NonLeadJob {
		t.Fatalf("a chat job seeker: %q", k)
	}
	if k := f.ChatKind("nataka attachment kwenu"); k != NonLeadAttachment {
		t.Fatalf("a Swahili attachment ask: %q", k)
	}
}
