package adcampaigns

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// Notices for budget changes (plan section O): a raise waiting for approval goes on WhatsApp, with
// Approve and Not now buttons, to the approving users who wrote to the assistant lately and whose
// 24-hour window is open (MarketFlow never writes first outside it); the campaign page always
// shows it too. A campaign MarketFlow paused at its limit or end is emailed to the approving users
// and sent on WhatsApp the same way.

// Reply ids of the WhatsApp buttons; the worker's assistant handles them (whatsapp_assistant.go).
const (
	ReplyApprove = "mf:budget:yes:"
	ReplyDismiss = "mf:budget:no:"
)

// ApproverRoles may approve a raise (the same roles that approve an ad).
var ApproverRoles = creative.ApprovalRoles

// Notifier sends the notices. Any nil part sends nothing on that channel.
type Notifier struct {
	DB     *ent.Client
	RDB    *redis.Client
	WA     *creative.PlatformWhatsApp
	Notif  *notifications.Client
	AppURL string
	Logger *zap.Logger
}

// numbers are the approving users' remembered assistant numbers (worker daily_brief_whatsapp.go
// keeps them under these keys).
func (n *Notifier) numbers(ctx context.Context, tid uuid.UUID) []string {
	if n.RDB == nil {
		return nil
	}
	users, err := n.RDB.SMembers(ctx, "mf:wa:brief-users:"+tid.String()).Result()
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, uid := range users {
		id, err := uuid.Parse(uid)
		if err != nil {
			continue
		}
		number, err := n.RDB.Get(ctx, creative.AssistantNumberKey(tid, uid)).Result()
		if err != nil || number == "" || seen[number] || !rbac.AuthUserHasAnyRole(ctx, n.DB, tid, id, ApproverRoles) {
			continue
		}
		seen[number] = true
		out = append(out, number)
	}
	return out
}

func (n *Notifier) link(ctx context.Context, tid uuid.UUID, rec BudgetRec) string {
	base := strings.TrimRight(n.AppURL, "/")
	if base == "" || n.DB == nil {
		return ""
	}
	t, err := n.DB.Tenant.Get(ctx, tid)
	if err != nil || t.Slug == "" {
		return ""
	}
	return base + "/" + t.Slug + "/campaigns/live/" + rec.Platform + "/" + rec.AccountID + "/" + rec.CampaignID
}

func campaignLabel(rec BudgetRec) string {
	if rec.CampaignName != "" {
		return "\"" + rec.CampaignName + "\""
	}
	return "campaign " + rec.CampaignID
}

// Pending asks the approving users to approve a raise.
func (n *Notifier) Pending(ctx context.Context, tid uuid.UUID, rec BudgetRec) {
	if n.WA == nil {
		return
	}
	text := fmt.Sprintf("%s change on %s waits for your approval: %s.", platformName(rec.Platform), campaignLabel(rec), strings.TrimPrefix(rec.Title, "Raise: "))
	if len(rec.Points) > 0 {
		text += "\n" + strings.Join(rec.Points, "\n")
	}
	if l := n.link(ctx, tid, rec); l != "" {
		text += "\n\nOr open it in MarketFlow: " + l
	}
	ia := &notifications.WhatsAppInteractive{Body: text, Buttons: []notifications.WhatsAppButton{
		{ID: ReplyApprove + rec.ID, Title: "Approve"}, {ID: ReplyDismiss + rec.ID, Title: "Not now"}}}
	for _, to := range n.numbers(ctx, tid) {
		if !n.WA.InWindow(ctx, to) {
			continue
		}
		if err := n.WA.SendRich(ctx, to, text, ia, "budget-pending-"+rec.ID+"-"+to); err != nil && n.Logger != nil {
			n.Logger.Warn("budget approval not sent on WhatsApp", zap.String("record", rec.ID), zap.Error(err))
		}
	}
}

// Reached tells the approving users MarketFlow paused a campaign at its limit or end.
func (n *Notifier) Reached(ctx context.Context, tid uuid.UUID, rec BudgetRec) {
	text := fmt.Sprintf("MarketFlow paused your %s %s: %s. %s.", platformName(rec.Platform), campaignLabel(rec),
		strings.ToLower(rec.Title[:1])+rec.Title[1:], strings.Join(rec.Points, ". "))
	link := n.link(ctx, tid, rec)
	if link != "" {
		text += "\n\nOpen it: " + link
	}
	if n.Notif != nil && n.DB != nil {
		if emails, err := rbac.TenantAdminEmails(ctx, n.DB, tid, ApproverRoles); err == nil {
			for _, email := range emails {
				if err := n.Notif.Send(ctx, tid.String(), notifications.Message{
					Channel: "email", Recipient: email, Subject: "We paused a campaign at your limit", Body: text,
					Metadata:       map[string]string{"source": "marketflow-worker", "kind": "campaign_budget_reached"},
					IdempotencyKey: "budget-reached-" + rec.ID + "-" + email,
				}); err != nil && n.Logger != nil {
					n.Logger.Warn("budget notice not sent", zap.String("record", rec.ID), zap.Error(err))
				}
			}
		}
	}
	if n.WA == nil {
		return
	}
	for _, to := range n.numbers(ctx, tid) {
		if n.WA.InWindow(ctx, to) {
			_ = n.WA.Send(ctx, to, text, "budget-reached-"+rec.ID+"-"+to)
		}
	}
}

// Moved tells the approving users MarketFlow moved budget between two platforms of one Run ads
// plan, with the reason and where to undo it (email, and WhatsApp in their window).
func (n *Notifier) Moved(ctx context.Context, tid uuid.UUID, m Move) {
	text := fmt.Sprintf("MarketFlow moved budget from your %s campaign %s to your %s campaign %s, so more of it goes where results cost less. The plan's total stays the same.\n\n%s\n%s",
		platformName(m.From.Platform), campaignLabel(m.From), platformName(m.To.Platform), campaignLabel(m.To),
		m.From.Title+". "+strings.Join(m.From.Points, ". ")+".", m.To.Title+". "+strings.Join(m.To.Points[min(1, len(m.To.Points)):], ". ")+".")
	if link := n.link(ctx, tid, m.To); link != "" {
		text += "\n\nUndo either change on the campaign page: " + link
	}
	if n.Notif != nil && n.DB != nil {
		if emails, err := rbac.TenantAdminEmails(ctx, n.DB, tid, ApproverRoles); err == nil {
			for _, email := range emails {
				if err := n.Notif.Send(ctx, tid.String(), notifications.Message{
					Channel: "email", Recipient: email, Subject: "We moved budget to your better campaign", Body: text,
					Metadata:       map[string]string{"source": "marketflow-worker", "kind": "campaign_budget_moved"},
					IdempotencyKey: "budget-moved-" + m.To.ID + "-" + email,
				}); err != nil && n.Logger != nil {
					n.Logger.Warn("budget move notice not sent", zap.String("record", m.To.ID), zap.Error(err))
				}
			}
		}
	}
	if n.WA == nil {
		return
	}
	for _, to := range n.numbers(ctx, tid) {
		if n.WA.InWindow(ctx, to) {
			_ = n.WA.Send(ctx, to, text, "budget-moved-"+m.To.ID+"-"+to)
		}
	}
}

func platformName(p string) string {
	switch p {
	case Google:
		return "Google Ads"
	case Meta:
		return "Meta"
	case TikTok:
		return "TikTok"
	}
	return p
}
