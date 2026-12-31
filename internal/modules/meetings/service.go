package meetings

import (
	"context"
	"errors"
	"fmt"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/search"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// CalendarSyncer pushes a meeting to an external calendar (Google Calendar).
// Implementation lives in internal/integrations/gcal; kept as an interface here
// so the meetings package doesn't import Google SDKs directly.
type CalendarSyncer interface {
	Sync(ctx context.Context, m *ent.ScheduledMeeting) (*SyncResult, error)
	// SetCancelled cancels the meeting's calendar event (true) or confirms it again (false),
	// emailing the guest either way. ErrEventGone: the event no longer exists.
	SetCancelled(ctx context.Context, m *ent.ScheduledMeeting, cancelled bool) error
	// Remove deletes the meeting's calendar event; notify emails the guest a cancellation.
	// An event that is already gone is not an error.
	Remove(ctx context.Context, m *ent.ScheduledMeeting, notify bool) error
	// Move moves the meeting's calendar event to the row's time and emails the guest the updated
	// invite with the reason. ErrEventGone: the event no longer exists.
	Move(ctx context.Context, m *ent.ScheduledMeeting, reason string) error
}

// ErrEventGone: the meeting's calendar event was deleted outside MarketFlow.
var ErrEventGone = errors.New("calendar event no longer exists")

// ErrSlotTaken: a cancelled meeting cannot be restored because another meeting now holds its time.
var ErrSlotTaken = errors.New("another meeting now holds this time")

// ErrInvalidStatus: a status outside the meeting lifecycle.
var ErrInvalidStatus = errors.New("invalid meeting status")

// Meeting statuses.
const (
	StatusScheduled   = "scheduled"
	StatusCompleted   = "completed"
	StatusNoShow      = "no_show"
	StatusCancelled   = "cancelled"
	StatusRescheduled = "rescheduled"
)

var validStatuses = map[string]bool{
	StatusScheduled: true, StatusCompleted: true, StatusNoShow: true, StatusCancelled: true, StatusRescheduled: true,
}

// SyncResult describes the external event created by the syncer.
type SyncResult struct {
	EventID    string
	CalendarID string
	HTMLLink   string
	MeetURL    string
}

// Service handles scheduled meeting business logic.
type Service struct {
	client  *ent.Client
	calSync CalendarSyncer
	logger  *zap.Logger
}

// NewService creates a new scheduled meeting service. calSync may be nil; when
// set, every successful Create is mirrored to the external calendar.
func NewService(client *ent.Client, calSync CalendarSyncer, logger *zap.Logger) *Service {
	return &Service{
		client:  client,
		calSync: calSync,
		logger:  logger.Named("meetings"),
	}
}

// CreateInput contains the data needed to create a scheduled meeting.
type CreateInput struct {
	TenantID          uuid.UUID
	LeadID            *uuid.UUID
	ContactID         *uuid.UUID
	ExternalBookingID *string
	MeetingURL        *string
	ScheduledAt       time.Time
	DurationMinutes   *int
	MeetingType       *string
	Notes             *string
	Metadata          map[string]any
	// Attendee + organiser for calendar sync. When AttendeeEmail is set and
	// the tenant has a linked Google Calendar, the meeting is pushed to gcal
	// and the returned event details are persisted on the row.
	AttendeeEmail  *string
	AttendeeName   *string
	OrganizerEmail *string
	// SkipCalendarSync forces a local-only record, for callers whose booking
	// already originated on the external calendar being synced to.
	SkipCalendarSync bool
}

// UpdateInput contains the data to update a scheduled meeting.
type UpdateInput struct {
	LeadID            *uuid.UUID
	ContactID         *uuid.UUID
	ExternalBookingID *string
	MeetingURL        *string
	ScheduledAt       *time.Time
	DurationMinutes   *int
	MeetingType       *string
	Status            *string
	Notes             *string
	Metadata          map[string]any
}

// ListInput contains filtering/pagination for listing meetings.
type ListInput struct {
	TenantID    uuid.UUID
	Status      *string
	MeetingType *string
	DateFrom    *time.Time
	DateTo      *time.Time
	// Search matches the attendee's name or email; every word must match.
	Search string
	// Ascending lists the soonest first (upcoming meetings); the default is latest first.
	Ascending bool
	// Booker is "existing" for meetings an existing customer booked, "new" for the rest.
	Booker string
	Limit  int
	Offset    int
}

// Create creates a new scheduled meeting.
func (s *Service) Create(ctx context.Context, in CreateInput) (*ent.ScheduledMeeting, error) {
	builder := s.client.ScheduledMeeting.Create().
		SetTenantID(in.TenantID).
		SetScheduledAt(in.ScheduledAt)

	if in.LeadID != nil {
		builder.SetNillableLeadID(in.LeadID)
	}
	if in.ContactID != nil {
		builder.SetNillableContactID(in.ContactID)
	}
	if in.ExternalBookingID != nil {
		builder.SetNillableExternalBookingID(in.ExternalBookingID)
	}
	if in.MeetingURL != nil {
		builder.SetNillableMeetingURL(in.MeetingURL)
	}
	if in.DurationMinutes != nil {
		builder.SetNillableDurationMinutes(in.DurationMinutes)
	}
	if in.MeetingType != nil {
		builder.SetNillableMeetingType(in.MeetingType)
	}
	if in.Notes != nil {
		builder.SetNillableNotes(in.Notes)
	}
	if in.AttendeeEmail != nil {
		builder.SetNillableAttendeeEmail(in.AttendeeEmail)
	}
	if in.AttendeeName != nil {
		builder.SetNillableAttendeeName(in.AttendeeName)
	}
	if in.OrganizerEmail != nil {
		builder.SetNillableOrganizerEmail(in.OrganizerEmail)
	}
	if in.Metadata != nil {
		builder.SetMetadata(in.Metadata)
	}

	result, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create meeting: %w", err)
	}

	s.logger.Info("meeting created",
		zap.String("id", result.ID.String()),
		zap.String("tenant_id", in.TenantID.String()),
	)
	// A booked meeting marks a lead that is still new contacted (owner, 2026-11-24), which also
	// ends its automatic follow-up and reminders.
	if in.LeadID != nil {
		if _, err := leadresponse.MarkContacted(ctx, s.client, in.TenantID, *in.LeadID, time.Now()); err != nil {
			s.logger.Warn("mark lead contacted", zap.String("lead", in.LeadID.String()), zap.Error(err))
		}
		if _, err := adconversions.BookedMeeting(ctx, s.client, in.TenantID, *in.LeadID); err != nil {
			s.logger.Warn("booking conversion not queued", zap.String("lead", in.LeadID.String()), zap.Error(err))
		}
	}

	// Mirror to Google Calendar when a syncer is configured and the caller
	// hasn't opted out. Failures are logged but non-fatal: the local record
	// remains authoritative.
	if !in.SkipCalendarSync && s.calSync != nil {
		result, _ = s.pushToCalendar(ctx, result)
	}

	return result, nil
}

// pushToCalendar creates the meeting's calendar event and stores its ids on the row. It returns
// the row (updated when the event was made) and the sync error, which callers treat as non-fatal.
func (s *Service) pushToCalendar(ctx context.Context, m *ent.ScheduledMeeting) (*ent.ScheduledMeeting, error) {
	sync, err := s.calSync.Sync(ctx, m)
	if err != nil {
		s.logger.Warn("gcal sync failed", zap.String("meeting", m.ID.String()), zap.Error(err))
		return m, err
	}
	if sync == nil || sync.EventID == "" {
		return m, nil
	}
	upd := s.client.ScheduledMeeting.UpdateOneID(m.ID).
		SetGoogleEventID(sync.EventID).
		SetGoogleCalendarID(sync.CalendarID).
		SetGoogleEventLink(sync.HTMLLink)
	if sync.MeetURL != "" && (m.MeetingURL == nil || *m.MeetingURL == "") {
		upd.SetMeetingURL(sync.MeetURL)
	}
	saved, err := upd.Save(ctx)
	if err != nil {
		s.logger.Warn("persist gcal fields", zap.Error(err))
		return m, err
	}
	s.logger.Info("meeting synced to gcal", zap.String("meeting", m.ID.String()), zap.String("event_id", sync.EventID))
	return saved, nil
}

// syncStatusChange mirrors a cancel or a restore to the calendar event and returns a message for
// the person when the calendar could not be updated (the local change stands either way).
func (s *Service) syncStatusChange(ctx context.Context, before string, m *ent.ScheduledMeeting) (*ent.ScheduledMeeting, string) {
	if s.calSync == nil || before == m.Status {
		return m, ""
	}
	hasEvent := m.GoogleEventID != nil && *m.GoogleEventID != ""
	switch {
	case m.Status == StatusCancelled && hasEvent:
		if err := s.calSync.SetCancelled(ctx, m, true); err != nil && !errors.Is(err, ErrEventGone) {
			s.logger.Warn("gcal cancel failed", zap.String("meeting", m.ID.String()), zap.Error(err))
			return m, "The meeting is cancelled here, but Google Calendar could not be updated, so the guest was not told. Cancel the event in Google Calendar too."
		}
	case before == StatusCancelled && m.Status == StatusScheduled:
		if hasEvent {
			err := s.calSync.SetCancelled(ctx, m, false)
			if err == nil {
				return m, ""
			}
			if !errors.Is(err, ErrEventGone) {
				s.logger.Warn("gcal restore failed", zap.String("meeting", m.ID.String()), zap.Error(err))
				return m, "The meeting is back on here, but Google Calendar could not be updated, so the guest was not told."
			}
		}
		// No event yet, or it was deleted in Google: book a new one (a fresh invite to the guest).
		saved, err := s.pushToCalendar(ctx, m)
		if err != nil {
			return saved, "The meeting is back on here, but a new Google Calendar invite could not be sent."
		}
		return saved, ""
	}
	return m, ""
}

// Get retrieves a scheduled meeting by ID within a tenant.
func (s *Service) Get(ctx context.Context, tenantID, meetingID uuid.UUID) (*ent.ScheduledMeeting, error) {
	result, err := s.client.ScheduledMeeting.Query().
		Where(
			scheduledmeeting.ID(meetingID),
			scheduledmeeting.TenantID(tenantID),
		).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("get meeting: %w", err)
	}
	return result, nil
}

// List retrieves scheduled meetings with filtering and pagination.
func (s *Service) List(ctx context.Context, in ListInput) ([]*ent.ScheduledMeeting, int, error) {
	query := s.client.ScheduledMeeting.Query().
		Where(scheduledmeeting.TenantID(in.TenantID))

	if in.Status != nil {
		query = query.Where(scheduledmeeting.StatusEQ(*in.Status))
	}
	if in.MeetingType != nil {
		query = query.Where(scheduledmeeting.MeetingTypeEQ(*in.MeetingType))
	}
	// Containment (@>) on the metadata, the form a jsonb GIN index serves.
	switch in.Booker {
	case "existing":
		query = query.Where(func(s *entsql.Selector) {
			s.Where(entsql.ExprP("COALESCE(" + s.C(scheduledmeeting.FieldMetadata) + `, '{}'::jsonb) @> '{"existing_customer":true}'::jsonb`))
		})
	case "new":
		query = query.Where(func(s *entsql.Selector) {
			s.Where(entsql.Not(entsql.ExprP("COALESCE(" + s.C(scheduledmeeting.FieldMetadata) + `, '{}'::jsonb) @> '{"existing_customer":true}'::jsonb`)))
		})
	}
	if in.DateFrom != nil {
		query = query.Where(scheduledmeeting.ScheduledAtGTE(*in.DateFrom))
	}
	if in.DateTo != nil {
		query = query.Where(scheduledmeeting.ScheduledAtLTE(*in.DateTo))
	}
	for _, t := range search.Terms(in.Search) {
		query = query.Where(scheduledmeeting.Or(scheduledmeeting.AttendeeNameContainsFold(t), scheduledmeeting.AttendeeEmailContainsFold(t)))
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count meetings: %w", err)
	}

	if in.Limit <= 0 {
		in.Limit = 20
	}
	if in.Limit > 100 {
		in.Limit = 100
	}

	order := ent.Desc(scheduledmeeting.FieldScheduledAt, scheduledmeeting.FieldID)
	if in.Ascending {
		order = ent.Asc(scheduledmeeting.FieldScheduledAt, scheduledmeeting.FieldID)
	}
	results, err := query.
		Order(order).
		Limit(in.Limit).
		Offset(in.Offset).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list meetings: %w", err)
	}

	return results, total, nil
}

// UpdateResult is the saved meeting plus a note for the person when its calendar event could not
// follow a cancel or a restore.
type UpdateResult struct {
	*ent.ScheduledMeeting
	CalendarWarning string `json:"calendar_warning,omitempty"`
}

// Update updates a scheduled meeting. A cancel cancels its Google Calendar event and a restore
// (cancelled back to scheduled) confirms it again, both with an email to the guest.
func (s *Service) Update(ctx context.Context, tenantID, meetingID uuid.UUID, in UpdateInput) (*UpdateResult, error) {
	if in.Status != nil && !validStatuses[*in.Status] {
		return nil, ErrInvalidStatus
	}
	existing, err := s.Get(ctx, tenantID, meetingID)
	if err != nil {
		return nil, err
	}
	before := existing.Status
	if before == StatusCancelled && in.Status != nil && *in.Status == StatusScheduled {
		if taken, err := s.slotTaken(ctx, existing); err != nil {
			return nil, err
		} else if taken {
			return nil, ErrSlotTaken
		}
	}

	builder := existing.Update()

	if in.LeadID != nil {
		builder.SetNillableLeadID(in.LeadID)
	}
	if in.ContactID != nil {
		builder.SetNillableContactID(in.ContactID)
	}
	if in.ExternalBookingID != nil {
		builder.SetNillableExternalBookingID(in.ExternalBookingID)
	}
	if in.MeetingURL != nil {
		builder.SetNillableMeetingURL(in.MeetingURL)
	}
	if in.ScheduledAt != nil {
		builder.SetScheduledAt(*in.ScheduledAt)
	}
	if in.DurationMinutes != nil {
		builder.SetDurationMinutes(*in.DurationMinutes)
	}
	if in.MeetingType != nil {
		builder.SetMeetingType(*in.MeetingType)
	}
	if in.Status != nil {
		builder.SetStatus(*in.Status)
	}
	if in.Notes != nil {
		builder.SetNillableNotes(in.Notes)
	}
	if in.Metadata != nil {
		// Only the keys sent change (null removes one), so the reschedule history and the brief's
		// sent mark stay.
		set, err := metakeys.Set(in.Metadata)
		if err != nil {
			return nil, fmt.Errorf("update meeting: %w", err)
		}
		builder.Modify(set)
	}

	result, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("update meeting: %w", err)
	}

	result, warning := s.syncStatusChange(ctx, before, result)
	return &UpdateResult{ScheduledMeeting: result, CalendarWarning: warning}, nil
}

// slotTaken reports whether another scheduled meeting of the tenant overlaps m's time (checked
// before a cancelled meeting is restored; bookings made after the cancel may hold it).
func (s *Service) slotTaken(ctx context.Context, m *ent.ScheduledMeeting) (bool, error) {
	start := m.ScheduledAt
	end := start.Add(time.Duration(max(m.DurationMinutes, 1)) * time.Minute)
	// A meeting starting before m can still run into it; 24 h bounds the scan (no meeting is longer).
	others, err := s.client.ScheduledMeeting.Query().Where(
		scheduledmeeting.TenantID(m.TenantID), scheduledmeeting.IDNEQ(m.ID),
		scheduledmeeting.StatusEQ(StatusScheduled),
		scheduledmeeting.ScheduledAtLT(end), scheduledmeeting.ScheduledAtGT(start.Add(-24*time.Hour)),
	).All(ctx)
	if err != nil {
		return false, fmt.Errorf("check meeting time: %w", err)
	}
	for _, o := range others {
		if o.ScheduledAt.Add(time.Duration(max(o.DurationMinutes, 1)) * time.Minute).After(start) {
			return true, nil
		}
	}
	return false, nil
}

// RemoveCalendarEvent deletes the meeting's Google Calendar event and forgets its ids, keeping the
// meeting row (a person's erasure: Google holds their email on the invite). The guest is told
// only when the meeting was still on. A meeting without an event is a no-op.
func (s *Service) RemoveCalendarEvent(ctx context.Context, tenantID, meetingID uuid.UUID) error {
	m, err := s.Get(ctx, tenantID, meetingID)
	if err != nil {
		return err
	}
	if s.calSync == nil || m.GoogleEventID == nil || *m.GoogleEventID == "" {
		return nil
	}
	notify := m.Status == StatusScheduled && m.ScheduledAt.After(time.Now())
	if err := s.calSync.Remove(ctx, m, notify); err != nil {
		return fmt.Errorf("remove calendar event: %w", err)
	}
	return s.client.ScheduledMeeting.UpdateOneID(m.ID).
		ClearGoogleEventID().ClearGoogleCalendarID().ClearGoogleEventLink().Exec(ctx)
}

// Delete removes a meeting for good, and its Google Calendar event with it. A meeting still on
// is cancelled to the guest by Google; one already cancelled is removed without a second email.
// The row goes even when the calendar cannot be reached; the warning then says so.
func (s *Service) Delete(ctx context.Context, tenantID, meetingID uuid.UUID) (string, error) {
	existing, err := s.Get(ctx, tenantID, meetingID)
	if err != nil {
		return "", err
	}
	warning := ""
	if s.calSync != nil && existing.GoogleEventID != nil && *existing.GoogleEventID != "" {
		notify := existing.Status == StatusScheduled && existing.ScheduledAt.After(time.Now())
		if err := s.calSync.Remove(ctx, existing, notify); err != nil {
			s.logger.Warn("gcal delete failed", zap.String("meeting", existing.ID.String()), zap.Error(err))
			warning = "The meeting is deleted here, but its Google Calendar event could not be removed. Delete it in Google Calendar too."
		}
	}
	if err := s.client.ScheduledMeeting.DeleteOneID(existing.ID).Exec(ctx); err != nil {
		return "", fmt.Errorf("delete meeting: %w", err)
	}
	return warning, nil
}
