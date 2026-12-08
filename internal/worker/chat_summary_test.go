package worker

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestRenderChatSummary(t *testing.T) {
	lead := uuid.New()
	s := &ent.ChatSession{
		StartedAt:    time.Date(2026, 12, 8, 7, 5, 0, 0, time.UTC),
		MessageCount: 4,
		Escalations:  1,
		LeadID:       &lead,
		Messages: []map[string]any{
			{"role": "user", "content": "I can't access my gift registry"},
			{"role": "assistant", "content": "Let me help."},
			{"role": "user", "content": "It is the one for Eunice's birthday"},
			{"role": "assistant", "content": "Found it."},
		},
	}
	subject, body := renderChatSummary("Hadia", s, "https://marketflow.example/hadia/inbox")
	if subject != "Vera chat: I can't access my gift registry" {
		t.Fatalf("subject %q", subject)
	}
	for _, want := range []string{
		"Hello Hadia team,", "Tue 8 Dec at 10:05", "(4 messages)",
		"- I can't access my gift registry\n- It is the one for Eunice's birthday",
		"They left their details", "Vera passed them to your team", "https://marketflow.example/hadia/inbox",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Let me help") {
		t.Error("only the visitor's questions are listed")
	}
}
