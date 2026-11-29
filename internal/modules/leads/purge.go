package leads

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/customfieldvalue"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurturedeliveryevent"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/ent/task"
)

// MeetingRemover deletes one meeting with its Google Calendar event (meetings.Service.Delete) and
// returns a warning when the calendar could not be reached.
type MeetingRemover func(ctx context.Context, tenantID, meetingID uuid.UUID) (string, error)

// WithMeetingRemover lets DeletePermanent remove a lead's meetings from Google Calendar too.
func (s *Service) WithMeetingRemover(fn MeetingRemover) *Service {
	s.removeMeeting = fn
	return s
}

// DeletePermanent removes a lead for good (admins only; the everyday Delete marks it lost):
//   - its meetings, each with its Google Calendar event (the guest gets Google's cancellation
//     only for a meeting still on);
//   - its activities, tasks, custom field values, chat sessions and follow-up enrollments with
//     their delivery events;
//   - its own deals (no company account) with their activities, tasks and custom fields;
//   - its link on contacts and company deals, which are kept: a contact is the CRM's own record
//     of the person (other services may hold it) and a company deal holds others' history.
//
// The database part runs in one transaction. It returns a warning for any calendar event that
// could not be removed, and ent's not-found error for an unknown lead or another tenant's.
func (s *Service) DeletePermanent(ctx context.Context, tenantID, leadID uuid.UUID) (string, error) {
	if _, err := s.client.Lead.Query().Where(lead.ID(leadID), lead.TenantID(tenantID)).Only(ctx); err != nil {
		return "", err
	}
	warning := ""
	if s.removeMeeting != nil {
		ids, err := s.client.ScheduledMeeting.Query().
			Where(scheduledmeeting.TenantID(tenantID), scheduledmeeting.LeadID(leadID)).IDs(ctx)
		if err != nil {
			return "", fmt.Errorf("list lead meetings: %w", err)
		}
		for _, id := range ids {
			w, err := s.removeMeeting(ctx, tenantID, id)
			if err != nil && !ent.IsNotFound(err) {
				return "", fmt.Errorf("delete lead meeting: %w", err)
			}
			if w != "" {
				warning = "The lead is deleted, but a Google Calendar event could not be removed. Delete it in Google Calendar too."
			}
		}
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return "", err
	}
	if err := purgeLead(ctx, tx, tenantID, leadID); err != nil {
		_ = tx.Rollback()
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("delete lead: %w", err)
	}
	return warning, nil
}

func purgeLead(ctx context.Context, tx *ent.Tx, tid, id uuid.UUID) error {
	if _, err := tx.Activity.Delete().Where(activity.TenantID(tid), activity.EntityType("lead"), activity.EntityID(id)).Exec(ctx); err != nil {
		return fmt.Errorf("delete lead activities: %w", err)
	}
	if _, err := tx.Task.Delete().Where(task.TenantID(tid), task.EntityType("lead"), task.EntityID(id)).Exec(ctx); err != nil {
		return fmt.Errorf("delete lead tasks: %w", err)
	}
	if _, err := tx.CustomFieldValue.Delete().Where(customfieldvalue.TenantID(tid), customfieldvalue.EntityType("lead"), customfieldvalue.EntityID(id)).Exec(ctx); err != nil {
		return fmt.Errorf("delete lead custom fields: %w", err)
	}
	if _, err := tx.ChatSession.Delete().Where(chatsession.TenantID(tid), chatsession.LeadID(id)).Exec(ctx); err != nil {
		return fmt.Errorf("delete lead chats: %w", err)
	}
	enrollments, err := tx.NurtureEnrollment.Query().Where(nurtureenrollment.TenantID(tid), nurtureenrollment.LeadID(id)).IDs(ctx)
	if err != nil {
		return fmt.Errorf("list lead enrollments: %w", err)
	}
	if len(enrollments) > 0 {
		if _, err := tx.NurtureDeliveryEvent.Delete().Where(nurturedeliveryevent.TenantID(tid), nurturedeliveryevent.EnrollmentIDIn(enrollments...)).Exec(ctx); err != nil {
			return fmt.Errorf("delete lead delivery events: %w", err)
		}
		if _, err := tx.NurtureEnrollment.Delete().Where(nurtureenrollment.IDIn(enrollments...)).Exec(ctx); err != nil {
			return fmt.Errorf("delete lead enrollments: %w", err)
		}
	}
	// Any meeting left (no calendar remover configured) goes with the lead.
	if _, err := tx.ScheduledMeeting.Delete().Where(scheduledmeeting.TenantID(tid), scheduledmeeting.LeadID(id)).Exec(ctx); err != nil {
		return fmt.Errorf("delete lead meetings: %w", err)
	}
	if _, err := tx.Contact.Update().Where(contact.TenantID(tid), contact.LeadID(id)).ClearLeadID().Save(ctx); err != nil {
		return fmt.Errorf("unlink lead contacts: %w", err)
	}
	// The lead's own deals (no company account, made from its booking or chat) go with it, with
	// their activities, tasks and custom fields (owner 2026-11-29: nothing of a deleted lead stays
	// in the activity log). A company account's deal holds other people's history: unlinked only.
	personal, err := tx.Deal.Query().Where(deal.TenantID(tid), deal.LeadID(id), deal.AccountIDIsNil()).IDs(ctx)
	if err != nil {
		return fmt.Errorf("list lead deals: %w", err)
	}
	if len(personal) > 0 {
		if _, err := tx.Activity.Delete().Where(activity.TenantID(tid), activity.EntityType("deal"), activity.EntityIDIn(personal...)).Exec(ctx); err != nil {
			return fmt.Errorf("delete deal activities: %w", err)
		}
		if _, err := tx.Task.Delete().Where(task.TenantID(tid), task.EntityType("deal"), task.EntityIDIn(personal...)).Exec(ctx); err != nil {
			return fmt.Errorf("delete deal tasks: %w", err)
		}
		if _, err := tx.CustomFieldValue.Delete().Where(customfieldvalue.TenantID(tid), customfieldvalue.EntityType("deal"), customfieldvalue.EntityIDIn(personal...)).Exec(ctx); err != nil {
			return fmt.Errorf("delete deal custom fields: %w", err)
		}
		if _, err := tx.Deal.Delete().Where(deal.IDIn(personal...)).Exec(ctx); err != nil {
			return fmt.Errorf("delete lead deals: %w", err)
		}
	}
	if _, err := tx.Deal.Update().Where(deal.TenantID(tid), deal.LeadID(id)).ClearLeadID().Save(ctx); err != nil {
		return fmt.Errorf("unlink lead deals: %w", err)
	}
	if _, err := tx.Lead.Delete().Where(lead.ID(id), lead.TenantID(tid)).Exec(ctx); err != nil {
		return fmt.Errorf("delete lead: %w", err)
	}
	return nil
}
