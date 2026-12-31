package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// The Sales Rep's part of the daily follow-up tasks: a ready message to the person who went quiet.
// A person reads it, changes it and sends it; MarketFlow sends nothing (owner, 2026-12-26: drafts
// only).

// KeyFollowUpMessages switches the messages on (the default) or off, platform row or tenant row.
const KeyFollowUpMessages = "crm.follow_ups.messages"

const (
	// followUpMessageField is the writer's field (marketflow-ai team.FieldSpecs).
	followUpMessageField = "follow_up_message"
	// messageHeading stands above the message in the task's notes. The Tasks page (marketflow-ui
	// lib/crm/task-message.ts) cuts the notes here to show the message with a Copy button.
	messageHeading = "Message to send:"
	salesRepKey    = "sales_rep"
)

// WithWriter gives the job marketflow-ai's free field writer; without one the tasks carry no message.
func (j *CRMFollowUps) WithWriter(w *fieldsuggest.Client) *CRMFollowUps {
	j.writer = w
	return j
}

// writes reports whether the tenant's tasks get a message: the setting is on and the owner has not
// switched the Sales Rep off.
func (j *CRMFollowUps) writes(ctx context.Context, tenantID uuid.UUID) bool {
	if j.writer == nil || strings.EqualFold(svcconfig.Value(ctx, j.db, tenantID, KeyFollowUpMessages), "off") {
		return false
	}
	members, err := marketingos.NewService(j.db, nil, j.logger).TeamOverrides(ctx, tenantID)
	if err != nil {
		return false
	}
	for _, m := range members {
		if m.Key == salesRepKey && m.Disabled {
			return false
		}
	}
	return true
}

// message asks for the words, "" when there are none: the task is made either way. A writer that
// is down is not asked again until the next tick; the client has tried three times by then.
func (j *CRMFollowUps) message(ctx context.Context, tenantID uuid.UUID, about func() map[string]string) string {
	if !j.writing {
		return ""
	}
	form := about()
	if form == nil {
		return ""
	}
	out, err := j.writer.Suggest(ctx, tenantID, followUpMessageField, form)
	if err == nil {
		return strings.TrimSpace(out.Text)
	}
	var refused *fieldsuggest.Error
	if errors.As(err, &refused) && refused.Status == http.StatusUnprocessableEntity {
		return "" // these words did not pass the checks; the next person's may
	}
	j.writing, j.writerDown = false, true
	j.logger.Warn("follow-up tasks go without messages", zap.String("tenant", tenantID.String()), zap.Error(err))
	return ""
}

// withMessage puts the message under the reason in the task's notes.
func withMessage(why, message string) string {
	if message == "" {
		return why
	}
	return why + "\n\n" + messageHeading + "\n" + message
}

// leadForm is what the writer is told of a quiet lead, nil for one who opted out of messages. The
// lead's number and email stay here.
func (j *CRMFollowUps) leadForm(ctx context.Context, l *ent.Lead) map[string]string {
	if _, out, err := contactOptOuts(ctx, j.db, l.TenantID, "", deref(l.Phone)); out || err != nil {
		return nil // the task still comes, without a message
	}
	form := map[string]string{"first_name": deref(l.FirstName), "source": leadSource(l),
		"offer": strings.ReplaceAll(deref(l.Interest), "_", " ")}
	if c := leadCampaign(ctx, j.db, l); c != nil {
		form["ad_text"], _ = campaignPlan(c)["message"].(string)
	}
	j.lastWords(ctx, leadTimeline(l), form)
	return form
}

// dealForm is what the writer is told of a quiet deal, nil when it names no person who may be
// written to.
func (j *CRMFollowUps) dealForm(ctx context.Context, d *ent.Deal) map[string]string {
	var form map[string]string
	switch {
	case d.LeadID != nil:
		if l, err := j.db.Lead.Query().Where(lead.ID(*d.LeadID), lead.TenantID(d.TenantID)).Only(ctx); err == nil {
			form = j.leadForm(ctx, l)
		}
	case d.ContactID != nil:
		c, err := j.db.Contact.Query().Where(contact.ID(*d.ContactID), contact.TenantID(d.TenantID)).Only(ctx)
		if err != nil {
			break
		}
		if _, out, err := contactOptOuts(ctx, j.db, d.TenantID, "", deref(c.Phone)); out || err != nil {
			break
		}
		form = map[string]string{"first_name": deref(c.FirstName)}
		j.lastWords(ctx, timeline{TenantID: d.TenantID, Entity: "contact", ID: c.ID}, form)
	}
	if form == nil {
		return nil
	}
	form["deal"] = d.Title
	if d.Value != nil && *d.Value > 0 {
		form["deal"] += fmt.Sprintf(", %s %.0f", d.Currency, *d.Value)
	}
	if form["offer"] == "" {
		form["offer"] = d.Title
	}
	return form
}

// lastWords adds what each side wrote last, on any channel.
func (j *CRMFollowUps) lastWords(ctx context.Context, c timeline, form map[string]string) {
	for key, direction := range map[string]string{"last_message": "outbound", "last_reply": "inbound"} {
		a, err := j.db.Activity.Query().
			Where(activity.TenantID(c.TenantID), activity.EntityType(c.Entity), activity.EntityID(c.ID),
				activity.Direction(direction), activity.ActivityTypeIn(replyTypes...), activity.BodyNotNil()).
			Order(ent.Desc(activity.FieldPerformedAt)).First(ctx)
		if err == nil {
			form[key] = strings.TrimSpace(deref(a.Body))
		}
	}
}
