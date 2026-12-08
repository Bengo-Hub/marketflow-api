package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// A summary of every finished Vera widget conversation goes to the tenant's admins by email
// (owner, 7 December 2026). notifications-api adds the platform's CC address (svcconfig
// notifications.platform_cc_email) to every unlocked email, so the platform is always copied
// without a second send. The summary is built from the conversation itself, with no AI cost:
// what the visitor asked, whether they left their details, and any hand-over to a person.

const (
	// chatSummaryQuiet is how long a conversation stays quiet before it counts as finished.
	chatSummaryQuiet = 30 * time.Minute
	// chatSummaryWindow bounds how far back a run looks, so a first run never emails old chats.
	chatSummaryWindow = 7 * 24 * time.Hour
	// chatSummaryBatch bounds one run.
	chatSummaryBatch = 200
	// metaChatSummarySent on the session marks it summarised.
	metaChatSummarySent = "summary_sent_at"
	// chatSummaryOptOutKey in Tenant.metadata switches the summaries off when false.
	chatSummaryOptOutKey = marketingos.ChatSummariesKey
)

// ChatSummaries emails finished widget conversations to tenant admins.
type ChatSummaries struct {
	db        *ent.Client
	notif     *notifications.Client
	portalURL string
	every     time.Duration
	logger    *zap.Logger
	now       func() time.Time
}

// NewChatSummaries builds the job.
func NewChatSummaries(db *ent.Client, notif *notifications.Client, portalURL string, logger *zap.Logger) *ChatSummaries {
	return &ChatSummaries{db: db, notif: notif, portalURL: strings.TrimSuffix(portalURL, "/"), every: 5 * time.Minute,
		logger: logger.Named("chat-summaries"), now: time.Now}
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
	).Order(ent.Asc(chatsession.FieldLastActivityAt)).Limit(chatSummaryBatch * 5).All(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	tenants := map[uuid.UUID]*tenantSummaryTarget{}
	for _, s := range rows {
		if sent >= chatSummaryBatch {
			break
		}
		if _, done := s.Metadata[metaChatSummarySent]; done {
			continue
		}
		tgt, ok := tenants[s.TenantID]
		if !ok {
			tgt = j.target(ctx, s.TenantID)
			tenants[s.TenantID] = tgt
		}
		if tgt == nil {
			j.mark(ctx, s, "skipped") // switched off or nobody to tell: never retried
			continue
		}
		if j.send(ctx, tgt, s) {
			j.mark(ctx, s, now.UTC().Format(time.RFC3339))
			sent++
		}
	}
	return sent, nil
}

type tenantSummaryTarget struct {
	id         uuid.UUID
	name, slug string
	recipients []string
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
	return &tenantSummaryTarget{id: tenantID, name: t.Name, slug: t.Slug, recipients: to}
}

func (j *ChatSummaries) send(ctx context.Context, tgt *tenantSummaryTarget, s *ent.ChatSession) bool {
	subject, body := renderChatSummary(tgt.name, s, j.portalURL+"/"+tgt.slug+"/inbox")
	delivered := false
	for _, email := range tgt.recipients {
		err := j.notif.Send(ctx, tgt.id.String(), notifications.Message{
			Channel:        "email",
			Recipient:      email,
			Subject:        subject,
			Body:           body,
			Metadata:       map[string]string{"source": "marketflow-worker", "kind": "chat_summary"},
			IdempotencyKey: "chat-summary-" + s.ID.String() + "-" + email,
		})
		if err != nil {
			j.logger.Warn("chat summary not sent", zap.String("session", s.ID.String()), zap.Error(err))
			continue
		}
		delivered = true
	}
	return delivered
}

// mark records the summary on the session so it is never sent twice.
func (j *ChatSummaries) mark(ctx context.Context, s *ent.ChatSession, value string) {
	meta := make(map[string]any, len(s.Metadata)+1)
	for k, v := range s.Metadata {
		meta[k] = v
	}
	meta[metaChatSummarySent] = value
	if err := j.db.ChatSession.UpdateOneID(s.ID).SetMetadata(meta).Exec(ctx); err != nil {
		j.logger.Warn("chat summary not marked", zap.String("session", s.ID.String()), zap.Error(err))
	}
}

// renderChatSummary is the email: when, what the visitor asked, what came of it, and a link.
func renderChatSummary(tenantName string, s *ent.ChatSession, inboxLink string) (string, string) {
	var asked []string
	for _, m := range s.Messages {
		if role, _ := m["role"].(string); role == "user" {
			if c, _ := m["content"].(string); strings.TrimSpace(c) != "" {
				asked = append(asked, clipText(strings.TrimSpace(c), 200))
			}
		}
	}
	first := "a visitor's questions"
	if len(asked) > 0 {
		first = clipText(asked[0], 60)
	}
	subject := "Vera chat: " + first

	var b strings.Builder
	fmt.Fprintf(&b, "Hello %s team,\n\n", tenantName)
	fmt.Fprintf(&b, "A visitor chatted with Vera on your website, %s (%d messages).\n\n",
		s.StartedAt.In(nairobi()).Format("Mon 2 Jan at 15:04"), s.MessageCount)
	if len(asked) > 0 {
		b.WriteString("What they asked:\n")
		for i, q := range asked {
			if i == 8 {
				fmt.Fprintf(&b, "- and %d more\n", len(asked)-8)
				break
			}
			b.WriteString("- " + q + "\n")
		}
		b.WriteString("\n")
	}
	switch {
	case s.LeadID != nil:
		b.WriteString("They left their details, and they are in your leads.\n")
	case s.ContactID != nil:
		b.WriteString("They are one of your known customers.\n")
	default:
		b.WriteString("They did not leave contact details.\n")
	}
	if s.Escalations > 0 {
		b.WriteString("Vera passed them to your team: please check they got an answer.\n")
	}
	b.WriteString("\nRead the whole conversation: " + inboxLink + "\n")
	b.WriteString("\nTo stop these emails, switch off chat summaries in MarketFlow settings.")
	return subject, b.String()
}

func nairobi() *time.Location {
	if loc, err := time.LoadLocation("Africa/Nairobi"); err == nil {
		return loc
	}
	return time.FixedZone("EAT", 3*3600)
}
