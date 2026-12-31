package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// Every finished Vera widget conversation goes to the tenant's admins by email (owner, 7 December
// 2026), written out in full in the email itself, never as a link to the inbox (owner, 8 December
// 2026). The conversations a run finds for one tenant go in ONE email, so a busy hour or a first
// run is one message, not one per chat. notifications-api adds the platform's CC address (svcconfig
// notifications.platform_cc_email) to every unlocked email, so the platform is copied without a
// second send. Nothing here costs AI credits: the email is the conversation itself.

const (
	// chatSummaryQuiet is how long a conversation stays quiet before it counts as finished.
	chatSummaryQuiet = 30 * time.Minute
	// chatSummaryWindow bounds how far back a run looks, so a first run never emails old chats.
	chatSummaryWindow = 7 * 24 * time.Hour
	// chatSummaryScan bounds the sessions one run reads.
	chatSummaryScan = 1000
	// chatSummaryPerEmail is the most conversations one email carries; the rest go next run.
	chatSummaryPerEmail = 20
	// chatSummaryWeight bounds one email in bytes, after its first conversation. Gmail shows the
	// first 102 KB of a message and hides the rest behind a link.
	chatSummaryWeight = 75_000
	// chatSummaryMessageClip keeps one very long message from swamping the email.
	chatSummaryMessageClip = 1500
	// metaChatSummarySent on the session marks it summarised (RFC 3339, or "skipped").
	metaChatSummarySent = "summary_sent_at"
	// metaChatSummaryCount is how many messages the last summary covered, so a conversation the
	// visitor picks up again is summarised again from where the last email stopped.
	metaChatSummaryCount = "summary_sent_count"
	// chatSummaryOptOutKey in Tenant.metadata switches the summaries off when false.
	chatSummaryOptOutKey = marketingos.ChatSummariesKey
)

// ChatSummaries emails finished widget conversations to tenant admins.
type ChatSummaries struct {
	db     *ent.Client
	notif  *notifications.Client
	every  time.Duration
	logger *zap.Logger
	now    func() time.Time
}

// NewChatSummaries builds the job. portalURL is kept for the caller's signature; the email no
// longer links to the inbox.
func NewChatSummaries(db *ent.Client, notif *notifications.Client, _ string, logger *zap.Logger) *ChatSummaries {
	return &ChatSummaries{db: db, notif: notif, every: 5 * time.Minute, logger: logger.Named("chat-summaries"), now: time.Now}
}

// Run sends summaries every five minutes until ctx ends.
func (j *ChatSummaries) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := j.tick(ctx); err != nil {
				j.logger.Warn("chat summaries failed", zap.Error(err))
			} else if n > 0 {
				j.logger.Info("chat summaries sent", zap.Int("conversations", n))
			}
		}
	}
}

// chatPart is the part of one session an email carries: its messages from index from on.
type chatPart struct {
	s    *ent.ChatSession
	from int
}

func (j *ChatSummaries) tick(ctx context.Context) (int, error) {
	if j.notif == nil {
		return 0, nil
	}
	now := j.now()
	rows, err := j.db.ChatSession.Query().Where(
		chatsession.ChannelEQ("web_widget"),
		chatsession.LastActivityAtLT(now.Add(-chatSummaryQuiet)),
		chatsession.LastActivityAtGT(now.Add(-chatSummaryWindow)),
		chatsession.MessageCountGTE(2),
		notTestChat,
		summaryWaiting,
	).Order(ent.Asc(chatsession.FieldLastActivityAt)).Limit(chatSummaryScan).All(ctx)
	if err != nil {
		return 0, err
	}
	byTenant := map[uuid.UUID][]chatPart{}
	weight := map[uuid.UUID]int{}
	var order []uuid.UUID
	for _, s := range rows {
		from, due := summaryDue(s)
		if !due {
			continue
		}
		if _, seen := byTenant[s.TenantID]; !seen {
			order = append(order, s.TenantID)
		}
		w := chatMailWeight(s.Messages[from:])
		if n := len(byTenant[s.TenantID]); n == 0 || (n < chatSummaryPerEmail && weight[s.TenantID]+w <= chatSummaryWeight) {
			byTenant[s.TenantID] = append(byTenant[s.TenantID], chatPart{s: s, from: from})
			weight[s.TenantID] += w
		}
	}
	sent := 0
	stamp := now.UTC().Format(time.RFC3339)
	for _, tenantID := range order {
		parts := byTenant[tenantID]
		tgt := j.target(ctx, tenantID)
		if tgt == nil {
			for _, p := range parts {
				j.mark(ctx, p.s, "skipped") // switched off or nobody to tell: never retried
			}
			continue
		}
		if j.send(ctx, tgt, parts) {
			for _, p := range parts {
				j.mark(ctx, p.s, stamp)
			}
			sent += len(parts)
		}
	}
	return sent, nil
}

// summaryWaiting keeps the sessions never summarised, or with more messages than their last email
// covered, so finished ones take no place in the scan. summaryDue decides on the messages.
func summaryWaiting(s *entsql.Selector) {
	meta, msgs := s.C(chatsession.FieldMetadata), s.C(chatsession.FieldMessages)
	s.Where(entsql.Or(
		entsql.Not(sqljson.HasKey(meta, sqljson.Path(metaChatSummarySent))),
		entsql.ExprP(meta+"->>'"+metaChatSummarySent+"' <> 'skipped' AND "+
			"(CASE WHEN jsonb_typeof("+msgs+") = 'array' THEN jsonb_array_length("+msgs+") END) > ("+meta+"->>'"+metaChatSummaryCount+"')::numeric"),
	))
}

// summaryDue reports whether a session needs an email and from which message it starts. A session
// never summarised starts at 0. One summarised before is due again only when the visitor carried
// on after it, from the first message the last email did not carry. A session marked before the
// count was kept (or skipped) is never sent again, so this change cannot re-send old chats.
func summaryDue(s *ent.ChatSession) (int, bool) {
	sentAt, done := s.Metadata[metaChatSummarySent]
	if !done {
		return 0, true
	}
	if v, _ := sentAt.(string); v == "skipped" {
		return 0, false
	}
	n, ok := asCount(s.Metadata[metaChatSummaryCount])
	if !ok || n >= len(s.Messages) {
		return 0, false
	}
	// Only worth an email when the visitor wrote something new.
	for _, m := range s.Messages[n:] {
		if role, _ := m["role"].(string); role == "user" {
			return n, true
		}
	}
	return 0, false
}

func asCount(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	}
	return 0, false
}

type tenantSummaryTarget struct {
	t          *ent.Tenant
	recipients []string
	filter     leads.LeadFilter // the tenant's non-lead words, to name an applicant's chat
}

// target is who hears about a tenant's conversations, nil when summaries are off or no admin has
// an email.
func (j *ChatSummaries) target(ctx context.Context, tenantID uuid.UUID) *tenantSummaryTarget {
	t, err := j.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return nil
	}
	if on, ok := t.Metadata[chatSummaryOptOutKey].(bool); ok && !on {
		return nil
	}
	to, err := tenantAdminEmails(ctx, j.db, tenantID, briefRoles)
	if err != nil || len(to) == 0 {
		return nil
	}
	return &tenantSummaryTarget{t: t, recipients: to, filter: leads.PlatformLeadFilter().WithTenant(t.Metadata)}
}

func (j *ChatSummaries) send(ctx context.Context, tgt *tenantSummaryTarget, parts []chatPart) bool {
	sessions := make([]*ent.ChatSession, len(parts))
	for i, p := range parts {
		sessions[i] = p.s
	}
	who, err := chatVisitors(ctx, j.db, tgt.t, sessions)
	if err != nil {
		j.logger.Warn("chat summary without names", zap.String("tenant", tgt.t.ID.String()), zap.Error(err))
	}
	subject, mail := chatSummaryMail(tgt.filter, who, parts)
	key := summaryKey(parts)
	delivered := false
	for _, email := range tgt.recipients {
		err := j.notif.Send(ctx, tgt.t.ID.String(), notifications.Message{
			Channel:        "email",
			Recipient:      email,
			Subject:        subject,
			TemplateID:     chatMailTemplate,
			Data:           mail.data(tgt.t.Name),
			Metadata:       map[string]string{"source": "marketflow-worker", "kind": "chat_summary"},
			IdempotencyKey: "chat-summary-" + key + "-" + email,
		})
		if err != nil {
			j.logger.Warn("chat summary not sent", zap.String("tenant", tgt.t.ID.String()), zap.Error(err))
			continue
		}
		delivered = true
	}
	return delivered
}

// summaryKey names one email's content: the sessions and how far each runs.
func summaryKey(parts []chatPart) string {
	ids := make([]string, 0, len(parts))
	for _, p := range parts {
		ids = append(ids, fmt.Sprintf("%s:%d", p.s.ID, len(p.s.Messages)))
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return hex.EncodeToString(sum[:12])
}

// mark records the summary on the session, with how many messages it covered.
func (j *ChatSummaries) mark(ctx context.Context, s *ent.ChatSession, value string) {
	if err := mergeChatMeta(ctx, j.db, s.ID, map[string]any{
		metaChatSummarySent:  value,
		metaChatSummaryCount: len(s.Messages),
	}); err != nil {
		j.logger.Warn("chat summary not marked", zap.String("session", s.ID.String()), zap.Error(err))
	}
}

// chatSummaryMail is the email: each conversation in full on its own card, with who it was with
// (by session id, from chatVisitors) and what the team still has to do for them.
func chatSummaryMail(filter leads.LeadFilter, who map[uuid.UUID]chatVisitor, parts []chatPart) (string, chatMail) {
	m := chatMail{
		Title:  "A chat with Vera has finished",
		Intro:  "Here is the whole conversation from your website.",
		Footer: "To stop these emails, switch off chat summaries in MarketFlow settings.",
	}
	if len(parts) > 1 {
		m.Title = fmt.Sprintf("%d chats with Vera have finished", len(parts))
		m.Intro = "Here are the whole conversations from your website, one after the other."
	}
	for i, p := range parts {
		c := newChatCard(p.s, who[p.s.ID], p.from)
		if len(parts) > 1 {
			c.Label = fmt.Sprintf("Chat %d of %d", i+1, len(parts))
		}
		if p.s.LeadID == nil {
			c.Note = nonLeadNote(filter.ChatKind(leads.VisitorText(p.s.Messages)))
		}
		if promised(p.s) {
			c.ToDo = append(c.ToDo, "Vera promised them an answer. Please check that they got it.")
			if q := handoffQuestion(p.s); q != "" {
				c.ToDo = append(c.ToDo, "What it is about: "+q)
			}
		}
		m.Chats = append(m.Chats, c)
	}
	return chatSummarySubject(parts), m
}

// nonLeadNote names a chat that is not a sale, so the team answers it as what it is.
func nonLeadNote(kind string) string {
	switch kind {
	case leads.NonLeadAttachment:
		return "The visitor is asking for an attachment or internship, so this chat is not a lead."
	case leads.NonLeadJob:
		return "The visitor is asking about a job, so this chat is not a lead."
	case leads.NonLeadServiceOffer:
		return "The visitor is offering their own services, so this chat is not a lead."
	}
	return ""
}

func chatSummarySubject(parts []chatPart) string {
	if len(parts) > 1 {
		return fmt.Sprintf("Vera: %d website conversations", len(parts))
	}
	p := parts[0]
	for _, m := range p.s.Messages[p.from:] {
		if role, _ := m["role"].(string); role == "user" {
			if c, _ := m["content"].(string); strings.TrimSpace(c) != "" {
				return "Vera chat: " + clipText(strings.Join(strings.Fields(c), " "), 60)
			}
		}
	}
	return "Vera chat on your website"
}

func nairobi() *time.Location {
	if loc, err := time.LoadLocation("Africa/Nairobi"); err == nil {
		return loc
	}
	return time.FixedZone("EAT", 3*3600)
}
