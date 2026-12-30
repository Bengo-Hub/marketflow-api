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
		subject, body := renderHandoffAlert(t.Name, s)
		delivered := false
		for _, email := range to {
			if err := j.notif.Send(ctx, s.TenantID.String(), notifications.Message{
				Channel: "email", Recipient: email, Subject: subject, Body: body,
				Metadata:       map[string]string{"source": "marketflow-worker", "kind": "chat_handoff"},
				IdempotencyKey: "chat-handoff-" + s.ID.String() + "-" + email,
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

// renderHandoffAlert is the email: the question Vera could not answer, the conversation so far,
// and whether the visitor left a way to reach them.
func renderHandoffAlert(tenantName string, s *ent.ChatSession) (string, string) {
	q, _ := s.Metadata[metaHandoffQuestion].(string)
	q = strings.Join(strings.Fields(q), " ")
	var b strings.Builder
	fmt.Fprintf(&b, "Hello %s team,\n\n", tenantName)
	b.WriteString("A visitor on your website asked Vera something she could not answer, so she told them your team will get back to them. Please take this over.\n\n")
	if q != "" {
		fmt.Fprintf(&b, "Their question: \"%s\"\n\n", clipText(q, chatSummaryMessageClip))
	}
	b.WriteString("The conversation so far:\n\n")
	for _, m := range s.Messages {
		c, _ := m["content"].(string)
		c = strings.Join(strings.Fields(c), " ")
		if c == "" {
			continue
		}
		switch role, _ := m["role"].(string); role {
		case "user":
			b.WriteString("Visitor: " + clipText(c, chatSummaryMessageClip) + "\n\n")
		case "assistant":
			b.WriteString("Vera: " + clipText(c, chatSummaryMessageClip) + "\n\n")
		}
	}
	switch {
	case s.LeadID != nil:
		b.WriteString("They left their details: you will find them in your leads.\n\n")
	case s.ContactID != nil:
		b.WriteString("They are one of your known customers: you will find them in your contacts.\n\n")
	default:
		b.WriteString("They have not left contact details yet. Vera asked for a phone number or email; if they give one, it reaches your leads.\n\n")
	}
	subject := "A website visitor is waiting for your team"
	if q != "" {
		subject = "A visitor is waiting: \"" + clipText(q, 60) + "\""
	}
	return subject, b.String()
}
