package worker

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A handed-over session is due once; the alert carries the question and the conversation, and
// says the visitor left no contact when they did not.
func TestChatHandoffAlert(t *testing.T) {
	s := &ent.ChatSession{
		Metadata: map[string]any{metaHandoffAt: "2026-12-13T10:00:00Z", metaHandoffQuestion: "How do I get to my child performance"},
		Messages: []map[string]any{
			{"role": "user", "content": "How do I get to my child performance"},
			{"role": "assistant", "content": "I've passed your question to the team and someone will get back to you."},
		},
	}
	if !handoffDue(s) {
		t.Fatal("a fresh handoff must be due")
	}
	subject, body := renderHandoffAlert("CodeVertex", s)
	for _, want := range []string{"my child performance", "Visitor: How do I get", "Vera: I've passed", "not left contact details"} {
		if !strings.Contains(subject+body, want) {
			t.Errorf("alert lacks %q:\n%s\n%s", want, subject, body)
		}
	}
	s.Metadata[metaHandoffAlerted] = "2026-12-13T10:01:00Z"
	if handoffDue(s) {
		t.Error("an alerted handoff must not be sent again")
	}
	if handoffDue(&ent.ChatSession{Metadata: map[string]any{}}) {
		t.Error("a session without a handoff is never due")
	}
}
