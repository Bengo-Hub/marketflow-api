package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// A website visitor whose question Vera could not answer is told the team will get back to them;
// marketflow-ai records handoff_at and handoff_question on the chat session (owner, 13 Dec 2026:
// a parent's question on the Codevertex site was brushed off and nobody was told). This job tells
// the business at once, so a person takes over while the visitor is still there, instead of the
// summary email that comes only after the conversation ends.
const (
	metaHandoffAt       = "handoff_at"
	metaHandoffQuestion = "handoff_question"
	// metaHandoffAlerted marks the alert sent (RFC 3339, or "no_recipients").
	metaHandoffAlerted = "handoff_alerted_at"
	handoffScan        = 100
	handoffWindow      = 48 * time.Hour
)

// ChatHandoffs alerts tenant admins about website conversations Vera handed over.
type ChatHandoffs struct {
	db     *ent.Client
	notif  *notifications.Client
	every  time.Duration
	logger *zap.Logger
	now    func() time.Time
}

// NewChatHandoffs builds the job (one pass a minute, a read of our own table).
func NewChatHandoffs(db *ent.Client, notif *notifications.Client, logger *zap.Logger) *ChatHandoffs {
	return &ChatHandoffs{db: db, notif: notif, every: time.Minute, logger: logger.Named("chat-handoffs"), now: time.Now}
}

// Run alerts every minute until ctx ends.
func (j *ChatHandoffs) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := j.tick(ctx); err != nil {
				j.logger.Warn("chat handoff alerts failed", zap.Error(err))
			} else if n > 0 {
				j.logger.Info("chat handoff alerts sent", zap.Int("conversations", n))
			}
		}
	}
}

// handoffDue reports a session Vera handed over that the business has not been told about.
func handoffDue(s *ent.ChatSession) bool {
	at, _ := s.Metadata[metaHandoffAt].(string)
	_, alerted := s.Metadata[metaHandoffAlerted]
	return at != "" && !alerted
}

// handoffWaiting is handoffDue in SQL, so alerted conversations take no place in the scan.
func handoffWaiting(s *entsql.Selector) {
	s.Where(entsql.And(
		sqljson.HasKey(s.C(chatsession.FieldMetadata), sqljson.Path(metaHandoffAt)),
		entsql.Not(sqljson.HasKey(s.C(chatsession.FieldMetadata), sqljson.Path(metaHandoffAlerted))),
	))
}

func (j *ChatHandoffs) tick(ctx context.Context) (int, error) {
	if j.notif == nil {
		return 0, nil
	}
	rows, err := j.db.ChatSession.Query().Where(
		chatsession.EscalationsGT(0),
		chatsession.LastActivityAtGT(j.now().Add(-handoffWindow)),
		notTestChat,
		handoffWaiting,
	).Order(ent.Asc(chatsession.FieldLastActivityAt)).Limit(handoffScan).All(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, s := range rows {
		if !handoffDue(s) {
			continue
		}
		t, err := j.db.Tenant.Get(ctx, s.TenantID)
		if err != nil {
			continue
		}
		to, err := tenantAdminEmails(ctx, j.db, s.TenantID, briefRoles)
		if err != nil {
			continue // try again next pass
		}
		if len(to) == 0 {
			j.mark(ctx, s, "no_recipients")
			continue
		}
		who, err := chatVisitors(ctx, j.db, t, []*ent.ChatSession{s})
		if err != nil {
			j.logger.Warn("chat handoff alert without a name", zap.String("session", s.ID.String()), zap.Error(err))
		}
		subject, mail := handoffMail(s, who[s.ID])
		delivered := false
		for _, email := range to {
			if err := j.notif.Send(ctx, s.TenantID.String(), notifications.Message{
				Channel: "email", Recipient: email, Subject: subject,
				TemplateID: chatMailTemplate, Data: mail.data(t.Name),
				Metadata: map[string]string{"source": "marketflow-worker", "kind": "chat_handoff"},
				// A chat can wait for an answer twice (a form after the first alert), so the time counts.
				IdempotencyKey: fmt.Sprintf("chat-handoff-%s-%v-%s", s.ID, s.Metadata[metaHandoffAt], email),
			}); err != nil {
				j.logger.Warn("chat handoff alert not sent", zap.String("session", s.ID.String()), zap.Error(err))
				continue
			}
			delivered = true
		}
		if delivered {
			j.mark(ctx, s, j.now().UTC().Format(time.RFC3339))
			sent++
		}
	}
	return sent, nil
}

func (j *ChatHandoffs) mark(ctx context.Context, s *ent.ChatSession, value string) {
	if err := mergeChatMeta(ctx, j.db, s.ID, map[string]any{metaHandoffAlerted: value}); err != nil {
		j.logger.Warn("chat handoff not marked", zap.String("session", s.ID.String()), zap.Error(err))
	}
}

// handoffQuestion is what the visitor waits for, on one line.
func handoffQuestion(s *ent.ChatSession) string {
	q, _ := s.Metadata[metaHandoffQuestion].(string)
	return clipText(strings.Join(strings.Fields(q), " "), chatSummaryMessageClip)
}

// handoffMail is the email: what the visitor waits for, how to reach them, and the talk so far.
func handoffMail(s *ent.ChatSession, who chatVisitor) (string, chatMail) {
	c := newChatCard(s, who, 0)
	q := handoffQuestion(s)
	subject := "A website visitor is waiting for your answer"
	if q != "" {
		subject = "A visitor is waiting: \"" + clipText(q, 60) + "\""
		c.ToDo = append(c.ToDo, "What they wait for: "+q)
	}
	switch {
	case who.WhatsApp != "" || who.Phone != "":
		c.ToDo = append(c.ToDo, "Call or write to them now, while they still have the page open.")
	case who.Email != "":
		c.ToDo = append(c.ToDo, "Write to them now, while they still have the page open.")
	case s.LeadID == nil && s.ContactID == nil:
		c.ToDo = append(c.ToDo, "They have not left a phone number or email yet. Vera asked for one, and it comes to your leads the moment they give it.")
	}
	return subject, chatMail{
		Title: "A visitor is waiting for your answer",
		Intro: "Vera promised a visitor on your website an answer that only you can give. Send it now, so the promise is kept.",
		Chats: []chatCard{c},
	}
}
