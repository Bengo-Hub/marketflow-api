package worker

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

func chatFixture() *ent.ChatSession {
	lead := uuid.New()
	return &ent.ChatSession{
		ID:           uuid.New(),
		StartedAt:    time.Date(2026, 12, 8, 7, 5, 0, 0, time.UTC),
		MessageCount: 4,
		Escalations:  1,
		LeadID:       &lead,
		Metadata:     map[string]any{},
		Messages: []map[string]any{
			{"role": "user", "content": "I can't access my gift registry"},
			{"role": "assistant", "content": "Let me help."},
			{"role": "user", "content": "It is the one for\nEunice's birthday"},
			{"role": "assistant", "content": "Found it."},
		},
	}
}

func TestRenderChatSummaryCarriesTheWholeConversation(t *testing.T) {
	subject, m := chatSummaryMail(leads.PlatformLeadFilter(), nil, []chatPart{{s: chatFixture()}})
	if subject != "Vera chat: I can't access my gift registry" {
		t.Fatalf("subject %q", subject)
	}
	body := mailWords(m)
	for _, want := range []string{
		"Started Tuesday 8 December at 10:05",
		"Visitor: I can't access my gift registry\nVera: Let me help.\nVisitor: It is the one for\nVisitor: Eunice's birthday\nVera: Found it.",
		"In your leads", "Vera promised them an answer",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "/inbox") || strings.Contains(body, "http") {
		t.Errorf("the email carries the conversation, not a link:\n%s", body)
	}
}

func TestRenderChatSummariesOneEmailForSeveral(t *testing.T) {
	a, b := chatFixture(), chatFixture()
	b.Messages = append(b.Messages, map[string]any{"role": "user", "content": "Thanks"})
	subject, m := chatSummaryMail(leads.PlatformLeadFilter(), nil, []chatPart{{s: a}, {s: b, from: 4}})
	if subject != "Vera: 2 website conversations" {
		t.Fatalf("subject %q", subject)
	}
	body := mailWords(m)
	for _, want := range []string{"2 chats with Vera have finished", "Chat 1 of 2", "Chat 2 of 2", "continued since the last email", "Visitor: Thanks"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Count(body, "Found it.") != 1 {
		t.Errorf("a continued conversation carries only its new part:\n%s", body)
	}
}

// An applicant's chat says it is not a lead (22 Dec 2026: the team saw an attachment request
// beside "did not leave contact details" with no word that it was not a sale).
func TestRenderChatSummaryNamesAnApplicant(t *testing.T) {
	s := chatFixture()
	s.LeadID = nil
	s.Messages = []map[string]any{
		{"role": "user", "content": "To apply for an attachment"},
		{"role": "assistant", "content": "Applications are closed right now."},
	}
	_, m := chatSummaryMail(leads.PlatformLeadFilter(), nil, []chatPart{{s: s}})
	if body := mailWords(m); !strings.Contains(body, "asking for an attachment or internship, so this chat is not a lead") {
		t.Fatalf("applicant not named:\n%s", body)
	}
	_, m = chatSummaryMail(leads.PlatformLeadFilter(), nil, []chatPart{{s: chatFixture()}})
	if body := mailWords(m); strings.Contains(body, "not a lead") {
		t.Fatalf("a customer's chat is not labelled:\n%s", body)
	}
}

func TestSummaryDue(t *testing.T) {
	s := chatFixture()
	if from, due := summaryDue(s); !due || from != 0 {
		t.Fatalf("new session: %d %v", from, due)
	}
	// Marked before the count was kept: never again (no re-send of old chats).
	s.Metadata[metaChatSummarySent] = "2026-12-08T17:02:10Z"
	if _, due := summaryDue(s); due {
		t.Fatal("a legacy-marked session is not due")
	}
	s.Metadata[metaChatSummaryCount] = float64(4) // as read back from JSON
	if _, due := summaryDue(s); due {
		t.Fatal("nothing new since the email")
	}
	s.Messages = append(s.Messages, map[string]any{"role": "assistant", "content": "Anything else?"})
	if _, due := summaryDue(s); due {
		t.Fatal("only Vera spoke since: not worth an email")
	}
	s.Messages = append(s.Messages, map[string]any{"role": "user", "content": "Yes, the date"})
	if from, due := summaryDue(s); !due || from != 4 {
		t.Fatalf("visitor carried on: %d %v", from, due)
	}
	s.Metadata[metaChatSummarySent] = "skipped"
	if _, due := summaryDue(s); due {
		t.Fatal("skipped stays skipped")
	}
}
