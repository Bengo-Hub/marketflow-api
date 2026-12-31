package worker

import (
	"context"
	"regexp"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

// The mail the chat summary and the hand-off alert share: one card per conversation with who it
// was, how to reach them, what to do first, and the talk as chat bubbles. notifications-api draws
// it (templates/email/leads/chat_summary.html); testdata/chat_mail.json is the shape both sides
// test against.

// chatMailTemplate is the notification id of the mail.
const chatMailTemplate = "leads/chat_summary"

// metaChatTest marks a chat a MarketFlow person held to check the assistant (marketflow-ai sets it
// from the request). On 2026-12-31 six check questions reached a business as a real visitor's chat.
const metaChatTest = "test"

// notTestChat leaves those chats out of every mail.
func notTestChat(s *entsql.Selector) {
	s.Where(entsql.ExprP(s.C(chatsession.FieldMetadata) + "->>'" + metaChatTest + "' IS DISTINCT FROM 'true'"))
}

type (
	// chatMail is the mail's data.
	chatMail struct {
		Title  string     `json:"title"`
		Intro  string     `json:"intro"`
		Chats  []chatCard `json:"chats"`
		Footer string     `json:"footer,omitempty"`
	}
	// chatCard is one conversation. StatusKind picks the label's colour: lead, known or none.
	chatCard struct {
		Label      string        `json:"label,omitempty"`
		Name       string        `json:"name"`
		Status     string        `json:"status"`
		StatusKind string        `json:"status_kind"`
		Started    string        `json:"started"`
		Phone      string        `json:"phone,omitempty"`
		WhatsApp   string        `json:"whatsapp,omitempty"`
		Email      string        `json:"email,omitempty"`
		ToDo       []string      `json:"todo,omitempty"`
		Note       string        `json:"note,omitempty"`
		Messages   []chatMailMsg `json:"messages"`
	}
	chatMailMsg struct {
		Visitor bool           `json:"visitor"`
		Time    string         `json:"time,omitempty"`
		Lines   []chatMailLine `json:"lines"`
	}
	chatMailLine struct {
		Bullet bool           `json:"bullet,omitempty"`
		Parts  []chatMailPart `json:"parts"`
	}
	// chatMailPart is a run of text, or a link when URL is set.
	chatMailPart struct {
		Text string `json:"text"`
		URL  string `json:"url,omitempty"`
	}
)

// data is the send's data. brand heads the mail when the business has no saved branding.
func (m chatMail) data(brand string) map[string]any {
	return map[string]any{"brand_name": brand, "title": m.Title, "intro": m.Intro, "chats": m.Chats, "footer": m.Footer}
}

// chatVisitor is who a conversation was with, as far as the business knows them.
type chatVisitor struct{ Name, Phone, WhatsApp, Email string }

// chatVisitors reads the people behind the sessions, by session id, in at most two queries.
func chatVisitors(ctx context.Context, db *ent.Client, t *ent.Tenant, sessions []*ent.ChatSession) (map[uuid.UUID]chatVisitor, error) {
	var leadIDs, contactIDs []uuid.UUID
	for _, s := range sessions {
		if s.LeadID != nil {
			leadIDs = append(leadIDs, *s.LeadID)
		} else if s.ContactID != nil {
			contactIDs = append(contactIDs, *s.ContactID)
		}
	}
	country := deref(t.Country)
	person := func(first, last, phone, email *string) chatVisitor {
		p := strings.TrimSpace(deref(phone))
		return chatVisitor{
			Name:  strings.TrimSpace(strings.TrimSpace(deref(first)) + " " + strings.TrimSpace(deref(last))),
			Phone: p, WhatsApp: whatsAppChatLink(p, country), Email: strings.TrimSpace(deref(email)),
		}
	}
	people := map[uuid.UUID]chatVisitor{}
	if len(leadIDs) > 0 {
		rows, err := db.Lead.Query().Where(lead.TenantID(t.ID), lead.IDIn(leadIDs...)).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, l := range rows {
			people[l.ID] = person(l.FirstName, l.LastName, l.Phone, l.Email)
		}
	}
	if len(contactIDs) > 0 {
		rows, err := db.Contact.Query().Where(contact.TenantID(t.ID), contact.IDIn(contactIDs...)).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range rows {
			people[c.ID] = person(c.FirstName, c.LastName, c.Phone, c.Email)
		}
	}
	out := make(map[uuid.UUID]chatVisitor, len(sessions))
	for _, s := range sessions {
		if s.LeadID != nil {
			out[s.ID] = people[*s.LeadID]
		} else if s.ContactID != nil {
			out[s.ID] = people[*s.ContactID]
		}
	}
	return out, nil
}

// newChatCard is one conversation's card, with its messages from index from on.
func newChatCard(s *ent.ChatSession, who chatVisitor, from int) chatCard {
	c := chatCard{
		Name: who.Name, Phone: who.Phone, WhatsApp: who.WhatsApp, Email: who.Email,
		Started: "Started " + s.StartedAt.In(nairobi()).Format("Monday 2 January at 15:04"),
	}
	if c.Name == "" {
		c.Name = "Website visitor"
	}
	switch {
	case s.LeadID != nil:
		c.Status, c.StatusKind = "In your leads", "lead"
	case s.ContactID != nil:
		c.Status, c.StatusKind = "Known customer", "known"
	default:
		c.Status, c.StatusKind = "No contact details", "none"
	}
	if from > 0 {
		c.Started += ", continued since the last email"
	}
	c.Messages = chatMailMessages(s.Messages[from:])
	return c
}

// chatMailMessages lays the messages out in turn, with the hour, and the day when it changes.
func chatMailMessages(messages []map[string]any) []chatMailMsg {
	out := make([]chatMailMsg, 0, len(messages))
	day := ""
	for _, m := range messages {
		role, _ := m["role"].(string)
		if role != "user" && role != "assistant" {
			continue
		}
		text, _ := m["content"].(string)
		lines := mailLines(text)
		if len(lines) == 0 {
			continue
		}
		msg := chatMailMsg{Visitor: role == "user", Lines: lines}
		ts, _ := m["timestamp"].(string)
		if at, err := time.Parse(time.RFC3339, ts); err == nil {
			at = at.In(nairobi())
			msg.Time = at.Format("15:04")
			if d := at.Format("2 January"); d != day {
				if day != "" {
					msg.Time = d + ", " + msg.Time
				}
				day = d
			}
		}
		out = append(out, msg)
	}
	return out
}

var (
	mailLinkRe = regexp.MustCompile(`\[([^\]\n]{1,200})\]\((https?://[^\s)]+)\)|https?://[^\s<>"')\]]+`)
	mdMarkRe   = regexp.MustCompile(`\*\*|__|(?m)^\s{0,3}#{1,4}\s+`)
	mdItemRe   = regexp.MustCompile(`^\s*[*•-]\s+`)
)

// mailLines is a chat message line by line: lists as lists, links as links, no markup signs.
func mailLines(c string) []chatMailLine {
	var out []chatMailLine
	for _, line := range strings.Split(clipText(strings.TrimSpace(c), chatSummaryMessageClip), "\n") {
		text := mdItemRe.ReplaceAllString(line, "")
		l := chatMailLine{Bullet: text != line}
		add := func(s string) {
			if s = mdMarkRe.ReplaceAllString(s, ""); s != "" {
				l.Parts = append(l.Parts, chatMailPart{Text: s})
			}
		}
		at := 0
		text = strings.TrimSpace(text)
		for _, m := range mailLinkRe.FindAllStringSubmatchIndex(text, -1) {
			add(text[at:m[0]])
			if m[2] >= 0 {
				l.Parts = append(l.Parts, chatMailPart{Text: mdMarkRe.ReplaceAllString(text[m[2]:m[3]], ""), URL: text[m[4]:m[5]]})
				at = m[1]
				continue
			}
			u := strings.TrimRight(text[m[0]:m[1]], ".,;:!?")
			l.Parts = append(l.Parts, chatMailPart{Text: shortURL(u), URL: u})
			at = m[0] + len(u)
		}
		add(text[at:])
		if len(l.Parts) > 0 {
			out = append(out, l)
		}
	}
	return out
}

// shortURL is a link's address as a person would read it out: no scheme, not longer than a line.
func shortURL(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"), "www.")
	return clipText(strings.TrimSuffix(u, "/"), 45)
}

// chatMailWeight is about how many bytes a conversation takes in the mail: its text, and the
// markup of a bubble around each message.
func chatMailWeight(messages []map[string]any) int {
	n := 1500
	for _, m := range messages {
		c, _ := m["content"].(string)
		n += min(len(c), chatSummaryMessageClip) + 700
	}
	return n
}

// promised reports whether Vera told the visitor that an answer comes.
func promised(s *ent.ChatSession) bool {
	at, _ := s.Metadata[metaHandoffAt].(string)
	return at != "" || s.Escalations > 0
}
