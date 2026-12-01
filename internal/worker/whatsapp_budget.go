package worker

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/modules/adcampaigns"
)

// Budget raises approved from WhatsApp (plan section O): a raise of a running campaign's budget,
// limit or end date waits for an approving user, and the notice on WhatsApp carries Approve and
// Not now buttons (adcampaigns notice.go). A tap comes back here as the button's reply id; the
// sender is already a verified user with an approving role in the tenants listed, and the record
// must belong to one of them. The service re-checks the change (the campaign as it is now and the
// Run ads cap) and only one approval of a record ever writes.

// BudgetApprover acts on one budget record (adcampaigns.Service.BudgetAction).
type BudgetApprover func(ctx context.Context, tenantID, id uuid.UUID, action, by string) error

// WithBudgetApprovals handles the budget buttons.
func (h *WhatsAppAssistantHandler) WithBudgetApprovals(fn BudgetApprover) *WhatsAppAssistantHandler {
	h.budget = fn
	return h
}

// budgetReplyOf reads a budget button's reply id: the action and the record id.
func budgetReplyOf(replyID string) (string, uuid.UUID, bool) {
	var action, rest string
	switch {
	case strings.HasPrefix(replyID, adcampaigns.ReplyApprove):
		action, rest = "approve", strings.TrimPrefix(replyID, adcampaigns.ReplyApprove)
	case strings.HasPrefix(replyID, adcampaigns.ReplyDismiss):
		action, rest = "dismiss", strings.TrimPrefix(replyID, adcampaigns.ReplyDismiss)
	default:
		return "", uuid.Nil, false
	}
	id, err := uuid.Parse(rest)
	if err != nil {
		return "", uuid.Nil, false
	}
	return action, id, true
}

// budgetReply acts on a tapped budget button; handled is false when the message is not one.
func (h *WhatsAppAssistantHandler) budgetReply(ctx context.Context, in waInbound, sender string, tenants []assistantTenant) (bool, error) {
	action, id, ok := budgetReplyOf(in.ReplyID)
	if !ok || h.budget == nil {
		return false, nil
	}
	ids := make([]uuid.UUID, 0, len(tenants))
	for _, t := range tenants {
		ids = append(ids, t.ID)
	}
	row, err := h.db.AuditLog.Query().Where(auditlog.IDEQ(id), auditlog.TenantIDIn(ids...), auditlog.EventEQ(adcampaigns.EventOptimise)).Only(ctx)
	if err != nil {
		return true, h.reply(ctx, in, "That change is not one of your businesses' campaigns, or it is gone.")
	}
	if row.TenantID == nil {
		return true, h.reply(ctx, in, "That change is not one of your businesses' campaigns, or it is gone.")
	}
	err = h.budget(ctx, *row.TenantID, id, action, "WhatsApp "+sender)
	var be *adcampaigns.BudgetError
	switch {
	case err == nil && action == "approve":
		return true, h.reply(ctx, in, "Approved. The change is live on the platform; the campaign page shows it with Undo.")
	case err == nil:
		return true, h.reply(ctx, in, "Left as it is. You can still change it on the campaign page.")
	case errors.Is(err, adcampaigns.ErrNotNow):
		return true, h.reply(ctx, in, "That change was already handled.")
	case errors.As(err, &be):
		return true, h.reply(ctx, in, "It was not applied: "+be.Error()+" The change still waits on the campaign page.")
	default:
		h.logger.Warn("whatsapp budget approval", zap.String("record", id.String()), zap.Error(err))
		return true, h.reply(ctx, in, "The platform did not accept it just now. The change still waits on the campaign page; try again there.")
	}
}
