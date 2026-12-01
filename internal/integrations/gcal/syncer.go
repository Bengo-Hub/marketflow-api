package gcal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/meetings"
	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"go.uber.org/zap"
)

// Syncer implements meetings.CalendarSyncer by pushing the meeting into the
// tenant's Google Calendar. It pulls credentials from the ProviderSetting
// store: the platform-level OAuth client + the tenant's refresh_token.
type Syncer struct {
	db     *ent.Client
	keys   *encryption.KeyProvider
	logger *zap.Logger
}

// NewSyncer constructs a Syncer. keys decrypts the OAuth secrets stored in ProviderSetting.
func NewSyncer(db *ent.Client, keys *encryption.KeyProvider, logger *zap.Logger) *Syncer {
	return &Syncer{db: db, keys: keys, logger: logger.Named("gcal.syncer")}
}

// Sync pushes the meeting to the tenant's Google Calendar. Returns nil
// (without an error) when the tenant hasn't linked their calendar — the
// local record remains authoritative and the caller proceeds normally.
func (s *Syncer) Sync(ctx context.Context, m *ent.ScheduledMeeting) (*meetings.SyncResult, error) {
	if m == nil {
		return nil, nil
	}
	if m.AttendeeEmail == nil || *m.AttendeeEmail == "" {
		// No attendee to invite; don't bother with calendar sync.
		return nil, nil
	}

	// Platform OAuth client (shared).
	platform, err := loadPlatformCreds(ctx, s.db, s.keys)
	if err != nil {
		s.logger.Debug("gcal platform creds not configured", zap.Error(err))
		return nil, nil
	}
	// Tenant refresh token + calendar id.
	tenant, err := loadTenantCreds(ctx, s.db, s.keys, m.TenantID.String())
	if err != nil {
		s.logger.Debug("tenant has not linked Google Calendar",
			zap.String("tenant", m.TenantID.String()))
		return nil, nil
	}

	cli := New(platform, tenant)
	in := EventInput{
		Title:          fmt.Sprintf("MarketFlow: %s", humanMeetingType(m.MeetingType)),
		DurationMins:   m.DurationMinutes,
		StartsAt:       m.ScheduledAt,
		CreateMeetLink: m.MeetingURL == nil || *m.MeetingURL == "",
	}
	if m.AttendeeEmail != nil {
		in.AttendeeEmail = *m.AttendeeEmail
	}
	if m.AttendeeName != nil {
		in.AttendeeName = *m.AttendeeName
	}
	if m.OrganizerEmail != nil {
		in.OrganizerEmail = *m.OrganizerEmail
	}
	in.TeamEmails = s.teamGuests(ctx, m)
	if m.Notes != nil {
		in.Description = *m.Notes
	}
	// A booking made for one of the business's own reasons (owner 2026-11-29) is titled with it
	// and described with the business's own words; the visitor's note never goes on the invite.
	if br, ok := m.Metadata["booking_reason"].(map[string]any); ok {
		if label, _ := br["label"].(string); label != "" {
			in.Title = "MarketFlow: " + label
		}
		if desc, _ := br["description"].(string); desc != "" && in.Description == "" {
			in.Description = desc
		}
	}

	res, err := cli.CreateEvent(ctx, in)
	if err != nil {
		return nil, err
	}
	return &meetings.SyncResult{
		EventID:    res.EventID,
		CalendarID: res.CalendarID,
		HTMLLink:   res.HTMLLink,
		MeetURL:    res.MeetURL,
	}, nil
}

// eventClient is the calendar client for a meeting that has an event, or nil when there is
// nothing to update (no event, or calendar no longer linked: the caller gets an error then).
func (s *Syncer) eventClient(ctx context.Context, m *ent.ScheduledMeeting) (*Client, string, string, error) {
	if m == nil || m.GoogleEventID == nil || *m.GoogleEventID == "" {
		return nil, "", "", nil
	}
	platform, err := loadPlatformCreds(ctx, s.db, s.keys)
	if err != nil {
		return nil, "", "", fmt.Errorf("gcal platform creds: %w", err)
	}
	tenant, err := loadTenantCreds(ctx, s.db, s.keys, m.TenantID.String())
	if err != nil {
		return nil, "", "", fmt.Errorf("google calendar is not connected: %w", err)
	}
	calID := ""
	if m.GoogleCalendarID != nil {
		calID = *m.GoogleCalendarID
	}
	return New(platform, tenant), calID, *m.GoogleEventID, nil
}

// SetCancelled cancels (true) or confirms again (false) the meeting's event, emailing the guest.
func (s *Syncer) SetCancelled(ctx context.Context, m *ent.ScheduledMeeting, cancelled bool) error {
	cli, calID, eventID, err := s.eventClient(ctx, m)
	if err != nil || cli == nil {
		return err
	}
	status := "confirmed"
	if cancelled {
		status = "cancelled"
	}
	if err := cli.SetEventStatus(ctx, calID, eventID, status); err != nil {
		if errors.Is(err, ErrNotFound) {
			return meetings.ErrEventGone
		}
		return err
	}
	return nil
}

// Move moves the meeting's event to its new time (the row already holds it) and emails the guest
// the updated invite, with the reason at the top of the description.
func (s *Syncer) Move(ctx context.Context, m *ent.ScheduledMeeting, reason string) error {
	cli, calID, eventID, err := s.eventClient(ctx, m)
	if err != nil || cli == nil {
		return err
	}
	end := m.ScheduledAt.Add(time.Duration(max(m.DurationMinutes, 1)) * time.Minute)
	note := ""
	if reason != "" {
		note = "Moved: " + reason
	}
	if err := cli.MoveEvent(ctx, calID, eventID, m.ScheduledAt, end, note); err != nil {
		if errors.Is(err, ErrNotFound) {
			return meetings.ErrEventGone
		}
		return err
	}
	return nil
}

// Remove deletes the meeting's event; notify emails the guest a cancellation.
func (s *Syncer) Remove(ctx context.Context, m *ent.ScheduledMeeting, notify bool) error {
	cli, calID, eventID, err := s.eventClient(ctx, m)
	if err != nil || cli == nil {
		return err
	}
	return cli.DeleteEvent(ctx, calID, eventID, notify)
}

func humanMeetingType(t string) string {
	switch t {
	case "product_demo":
		return "Product demo"
	case "business_opportunity":
		return "Business opportunity call"
	case "follow_up":
		return "Follow-up"
	case "onboarding":
		return "Onboarding"
	default:
		if t == "" {
			return "Meeting"
		}
		return t
	}
}

// teamGuests are the business's admins and owners to invite to a booked meeting, so each gets it
// on their own calendar. Service config booking.invite_team (platform, tenant override) set to
// "off" invites only the visitor.
func (s *Syncer) teamGuests(ctx context.Context, m *ent.ScheduledMeeting) []string {
	if strings.EqualFold(svcconfig.Value(ctx, s.db, m.TenantID, "booking.invite_team"), "off") {
		return nil
	}
	emails, err := rbac.TenantAdminEmails(ctx, s.db, m.TenantID, rbac.NoticeRoles)
	if err != nil {
		s.logger.Warn("team guests", zap.String("tenant", m.TenantID.String()), zap.Error(err))
		return nil
	}
	return emails
}
