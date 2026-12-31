package meetings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
)

// Errors a reschedule answers.
var (
	ErrNotReschedulable = errors.New("only a scheduled meeting can be moved")
	ErrPastTime         = errors.New("pick a time in the future")
	ErrReasonRequired   = errors.New("say why the meeting moves (3 to 500 characters)")
)

// RescheduleInput moves a meeting (owner, 2026-12-01).
type RescheduleInput struct {
	StartAt         time.Time
	DurationMinutes int    // 0 keeps the current length
	Reason          string // shown to the guest in the updated invite
	By              string // who moved it, for the history
}

// Reschedule moves a scheduled meeting to a new time, keeps the old time and the reason in its
// history (metadata reschedules), and moves its Google Calendar event, which emails the guest the
// updated invite with the reason. The move stands when the calendar cannot follow; the warning
// says so, so the person can tell the guest.
func (s *Service) Reschedule(ctx context.Context, tenantID, meetingID uuid.UUID, in RescheduleInput) (*UpdateResult, error) {
	reason := strings.TrimSpace(in.Reason)
	if n := len([]rune(reason)); n < 3 || n > 500 {
		return nil, ErrReasonRequired
	}
	if !in.StartAt.After(time.Now()) {
		return nil, ErrPastTime
	}
	m, err := s.Get(ctx, tenantID, meetingID)
	if err != nil {
		return nil, err
	}
	if m.Status != StatusScheduled {
		return nil, ErrNotReschedulable
	}
	moved := *m
	moved.ScheduledAt = in.StartAt.UTC()
	if in.DurationMinutes > 0 {
		moved.DurationMinutes = in.DurationMinutes
	}
	if taken, err := s.slotTaken(ctx, &moved); err != nil {
		return nil, err
	} else if taken {
		return nil, ErrSlotTaken
	}

	history, _ := m.Metadata["reschedules"].([]any)
	history = append(history[:len(history):len(history)], map[string]any{
		"from": m.ScheduledAt.UTC().Format(time.RFC3339), "to": moved.ScheduledAt.Format(time.RFC3339),
		"reason": reason, "by": in.By, "at": time.Now().UTC().Format(time.RFC3339),
	})
	if len(history) > 20 {
		history = history[len(history)-20:]
	}
	set, err := metakeys.Set(map[string]any{"reschedules": history})
	if err != nil {
		return nil, fmt.Errorf("reschedule meeting: %w", err)
	}

	saved, err := m.Update().SetScheduledAt(moved.ScheduledAt).SetDurationMinutes(moved.DurationMinutes).
		Modify(set).Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("reschedule meeting: %w", err)
	}

	warning := ""
	hasEvent := saved.GoogleEventID != nil && *saved.GoogleEventID != ""
	switch {
	case s.calSync == nil:
		warning = "The meeting is moved here. Google Calendar is not connected, so tell the guest the new time yourself."
	case hasEvent:
		if err := s.calSync.Move(ctx, saved, reason); err != nil {
			if errors.Is(err, ErrEventGone) {
				// The event was deleted in Google: book a fresh invite at the new time.
				if fresh, perr := s.pushToCalendar(ctx, saved); perr == nil {
					saved = fresh
					break
				}
			}
			s.logger.Warn("gcal move failed", zap.String("meeting", saved.ID.String()), zap.Error(err))
			warning = "The meeting is moved here, but Google Calendar could not be updated, so the guest was not told. Move the event in Google Calendar too, or tell the guest."
		}
	default:
		fresh, perr := s.pushToCalendar(ctx, saved)
		if perr != nil {
			warning = "The meeting is moved here, but no Google Calendar invite could be sent. Tell the guest the new time."
		} else {
			saved = fresh
		}
	}
	return &UpdateResult{ScheduledMeeting: saved, CalendarWarning: warning}, nil
}
