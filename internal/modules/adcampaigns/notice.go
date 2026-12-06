package adcampaigns

import (
	"context"
	"fmt"
	"net/url"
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

// NoticeWhatsApp is what the notices need from creative.PlatformWhatsApp.
type NoticeWhatsApp interface {
	InWindow(ctx context.Context, to string) bool
	SendRich(ctx context.Context, to, text string, ia *notifications.WhatsAppInteractive, key string) error
	SendCTA(ctx context.Context, to, text, button, link, key string) error
	SendTemplate(ctx context.Context, to, kind string, params []string, button, text, key string) (bool, error)
}

// Notifier sends the notices. Any nil part sends nothing on that channel.
type Notifier struct {
	DB  *ent.Client
	RDB *redis.Client
	// WA is the platform number. A WhatsApp text never carries a link (notifications-api
	// docs/whatsapp-template-policy.md section 1): inside the window the campaign page is a link
	// button, outside it the mf_ads_change_pending template's URL button.
	WA     NoticeWhatsApp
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
	suffix := n.pagePath(ctx, tid, rec)
	if base == "" || suffix == "" {
		return ""
	}
	return base + "/" + suffix
}

// pagePath is the campaign page's path without a leading slash: the URL button suffix of the
// template (https://marketflow.codevertexafrica.com/{{1}}).
func (n *Notifier) pagePath(ctx context.Context, tid uuid.UUID, rec BudgetRec) string {
	if n.DB == nil {
		return ""
	}
	t, err := n.DB.Tenant.Get(ctx, tid)
	if err != nil || t.Slug == "" {
		return ""
	}
	// A live link needs all three parts; a missing one made /campaigns/live/... fall through to
	// the campaign page with id "live" (a 400). The campaigns list is the safe page then.
	if rec.Platform == "" || rec.AccountID == "" || rec.CampaignID == "" {
		return t.Slug + "/campaigns"
	}
	return t.Slug + "/campaigns/live/" + rec.Platform + "/" + url.PathEscape(rec.AccountID) + "/" + url.PathEscape(rec.CampaignID)
}

// business is the tenant's name for the template's greeting.
func (n *Notifier) business(ctx context.Context, tid uuid.UUID) string {
	if n.DB != nil {
		if t, err := n.DB.Tenant.Get(ctx, tid); err == nil && strings.TrimSpace(t.Name) != "" {
			return t.Name
		}
	}
	return "your business"
}

// PendingTemplateParams are mf_ads_change_pending_v1_btn's parameters: the business, the
// platform, the campaign and the change with its amounts ("daily budget KES 500 to KES 800").
func PendingTemplateParams(business string, rec BudgetRec) []string {
	campaign := strings.TrimSpace(rec.CampaignName)
	if campaign == "" {
		campaign = rec.CampaignID
	}
	change := strings.TrimSpace(strings.TrimPrefix(rec.Title, "Raise: "))
	if len(rec.Points) > 0 {
		change = strings.Join(rec.Points, ", ")
	}
	if change != "" {
		change = strings.ToLower(change[:1]) + change[1:]
	}
	return []string{clipParam(business, 60), platformName(rec.Platform), clipParam(campaign, 80), clipParam(change, 200)}
}

func clipParam(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-3]) + "..."
	}
	return s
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
	ia := &notifications.WhatsAppInteractive{Body: text, Buttons: []notifications.WhatsAppButton{
		{ID: ReplyApprove + rec.ID, Title: "Approve"}, {ID: ReplyDismiss + rec.ID, Title: "Not now"}}}
	var params []string
	suffix := n.pagePath(ctx, tid, rec)
	if suffix != "" {
		params = PendingTemplateParams(n.business(ctx, tid), rec)
	}
	for _, to := range n.numbers(ctx, tid) {
		key := "budget-pending-" + rec.ID + "-" + to
		var err error
		if n.WA.InWindow(ctx, to) {
			err = n.WA.SendRich(ctx, to, text, ia, key)
		} else if params != nil {
			// Outside the window only the approved template goes (no Approve button: the
			// campaign page has it). Until Meta approves it nothing goes on WhatsApp.
			_, err = n.WA.SendTemplate(ctx, to, creative.TemplateAdsChange, params, suffix, text, key)
		}
		if err != nil && n.Logger != nil {
			n.Logger.Warn("budget approval not sent on WhatsApp", zap.String("record", rec.ID), zap.Error(err))
		}
	}
}

// Reached tells the approving users MarketFlow paused a campaign at its limit or end.
func (n *Notifier) Reached(ctx context.Context, tid uuid.UUID, rec BudgetRec) {
	text := fmt.Sprintf("MarketFlow paused your %s %s: %s. %s.", platformName(rec.Platform), campaignLabel(rec),
		strings.ToLower(rec.Title[:1])+rec.Title[1:], strings.Join(rec.Points, ". "))
	link := n.link(ctx, tid, rec)
	mail := text
	if link != "" {
		mail += "\n\nOpen it: " + link
	}
	if n.Notif != nil && n.DB != nil {
		if emails, err := rbac.TenantAdminEmails(ctx, n.DB, tid, ApproverRoles); err == nil {
			for _, email := range emails {
				if err := n.Notif.Send(ctx, tid.String(), notifications.Message{
					Channel: "email", Recipient: email, Subject: "We paused a campaign at your limit", Body: mail,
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
	n.inWindowNotice(ctx, tid, text, link, "budget-reached-"+rec.ID)
}

// inWindowNotice sends text to the approving users whose window is open, with the link as a
// "View campaign" button (never in the text).
func (n *Notifier) inWindowNotice(ctx context.Context, tid uuid.UUID, text, link, keyPrefix string) {
	for _, to := range n.numbers(ctx, tid) {
		if !n.WA.InWindow(ctx, to) {
			continue
		}
		var err error
		if link != "" {
			err = n.WA.SendCTA(ctx, to, text, "View campaign", link, keyPrefix+"-"+to)
		} else {
			err = n.WA.SendRich(ctx, to, text, nil, keyPrefix+"-"+to)
		}
		if err != nil && n.Logger != nil {
			n.Logger.Warn("campaign notice not sent on WhatsApp", zap.String("key", keyPrefix), zap.Error(err))
		}
	}
}

// Moved tells the approving users MarketFlow moved budget between two platforms of one Run ads
// plan, with the reason and where to undo it (email, and WhatsApp in their window).
func (n *Notifier) Moved(ctx context.Context, tid uuid.UUID, m Move) {
	text := fmt.Sprintf("MarketFlow moved budget from your %s campaign %s to your %s campaign %s, so more of it goes where results cost less. The plan's total stays the same.\n\n%s\n%s",
		platformName(m.From.Platform), campaignLabel(m.From), platformName(m.To.Platform), campaignLabel(m.To),
		m.From.Title+". "+strings.Join(m.From.Points, ". ")+".", m.To.Title+". "+strings.Join(m.To.Points[min(1, len(m.To.Points)):], ". ")+".")
	link := n.link(ctx, tid, m.To)
	mail := text
	if link != "" {
		mail += "\n\nUndo either change on the campaign page: " + link
		text += "\n\nUndo either change on the campaign page."
	}
	if n.Notif != nil && n.DB != nil {
		if emails, err := rbac.TenantAdminEmails(ctx, n.DB, tid, ApproverRoles); err == nil {
			for _, email := range emails {
				if err := n.Notif.Send(ctx, tid.String(), notifications.Message{
					Channel: "email", Recipient: email, Subject: "We moved budget to your better campaign", Body: mail,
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
	n.inWindowNotice(ctx, tid, text, link, "budget-moved-"+m.To.ID)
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
