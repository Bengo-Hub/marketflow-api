package meetings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
)

// Interval is a busy stretch of time.
type Interval struct{ Start, End time.Time }

// Slot is one bookable start.
type Slot struct{ Start, End time.Time }

// ErrCalendarNotConnected: the business has no external calendar; only MarketFlow's own meetings
// count as busy then.
var ErrCalendarNotConnected = errors.New("no calendar connected")

// BusySource reads busy times from the business's external calendar (Google Calendar).
type BusySource interface {
	Busy(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]Interval, error)
}

// HoursSource gives the business's opening hours (nil: none set) and time zone, from the SSO.
type HoursSource func(ctx context.Context, tenantID uuid.UUID) (sharedcache.OpeningHours, *time.Location)

// defaultBookingHours apply when the business has set neither opening hours in the SSO nor its
// own booking hours: weekdays, 09:00 to 17:00.
var defaultBookingHours = sharedcache.OpeningHours{
	"monday": {{Open: 9 * 60, Close: 17 * 60}}, "tuesday": {{Open: 9 * 60, Close: 17 * 60}},
	"wednesday": {{Open: 9 * 60, Close: 17 * 60}}, "thursday": {{Open: 9 * 60, Close: 17 * 60}},
	"friday": {{Open: 9 * 60, Close: 17 * 60}},
}

// maxDaysRange bounds one days query (a two-month picker).
const maxDaysRange = 62

// Availability computes when a business can be booked: its hours (own override, else the SSO's,
// else the default) minus closed dates, minus every meeting MarketFlow holds and every busy time
// in the connected calendar, each widened by the business's gap between meetings, from the
// notice period up to the booking horizon.
type Availability struct {
	db    *ent.Client
	busy  BusySource
	hours HoursSource
	now   func() time.Time
}

// NewAvailability builds the engine; busy and hours may be nil (no calendar, default hours).
func NewAvailability(db *ent.Client, busy BusySource, hours HoursSource) *Availability {
	return &Availability{db: db, busy: busy, hours: hours, now: time.Now}
}

// DayPlan is the bookable slots of one date for one reason.
type DayPlan struct {
	Settings BookingSettings
	Reason   BookingReason
	Location *time.Location
	// Connected says whether an external calendar was read.
	Connected bool
	Slots     map[string][]Slot // by YYYY-MM-DD
}

// Plan computes the slots of every date in [from, to] (YYYY-MM-DD, in the business's time zone)
// for the reason, with one calendar read and one meetings query for the whole range.
func (a *Availability) Plan(ctx context.Context, tenantID uuid.UUID, from, to, reasonKey string) (*DayPlan, error) {
	set := LoadBookingSettings(ctx, a.db, tenantID)
	reason := set.Reason(reasonKey)
	var sso sharedcache.OpeningHours
	loc := sharedcache.TimezoneLocation("")
	if a.hours != nil {
		if h, l := a.hours(ctx, tenantID); l != nil {
			sso, loc = h, l
		}
	}
	first, err := time.ParseInLocation("2006-01-02", from, loc)
	if err != nil {
		return nil, fmt.Errorf("%w: from must be YYYY-MM-DD", ErrInvalidBookingSettings)
	}
	last, err := time.ParseInLocation("2006-01-02", to, loc)
	if err != nil || last.Before(first) || last.Sub(first) > maxDaysRange*24*time.Hour {
		return nil, fmt.Errorf("%w: to must be YYYY-MM-DD, on or after from, within %d days", ErrInvalidBookingSettings, maxDaysRange)
	}
	windowEnd := last.AddDate(0, 0, 2) // a period may run past midnight
	buffer := time.Duration(set.BufferMinutes) * time.Minute
	busy, connected, err := a.busyBetween(ctx, tenantID, first.Add(-24*time.Hour), windowEnd)
	if err != nil {
		return nil, err
	}
	for i := range busy {
		busy[i].Start, busy[i].End = busy[i].Start.Add(-buffer), busy[i].End.Add(buffer)
	}
	now := a.now()
	earliest := now.Add(time.Duration(set.MinNoticeHours) * time.Hour)
	latest := now.AddDate(0, 0, set.MaxDaysAhead)
	dur := time.Duration(set.MinutesFor(reason)) * time.Minute
	step := time.Duration(set.StepMinutes) * time.Minute
	override := set.overrideHours()

	plan := &DayPlan{Settings: set, Reason: reason, Location: loc, Connected: connected, Slots: map[string][]Slot{}}
	for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		if slices.Contains(set.ClosedDates, key) {
			continue
		}
		plan.Slots[key] = fitSlots(day, periodsFor(day, override, sso), busy, dur, step, earliest, latest)
	}
	return plan, nil
}

// periodsFor picks the day's hours: the business's own override for that weekday, else the SSO
// opening hours, else the default.
func periodsFor(day time.Time, override, sso sharedcache.OpeningHours) []sharedcache.OpeningPeriod {
	name := []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}[day.Weekday()]
	if override != nil {
		if p, ok := override[name]; ok {
			return p
		}
	}
	if sso != nil {
		return sso.PeriodsOn(day)
	}
	return defaultBookingHours.PeriodsOn(day)
}

// fitSlots lays starts every step from each period's opening, keeping those whose whole meeting
// fits in the period, after earliest, not after latest, and clear of every busy stretch.
func fitSlots(day time.Time, periods []sharedcache.OpeningPeriod, busy []Interval, dur, step time.Duration, earliest, latest time.Time) []Slot {
	out := []Slot{}
	if step <= 0 || dur <= 0 {
		return out
	}
	for _, p := range periods {
		open := day.Add(time.Duration(p.Open) * time.Minute)
		closeAt := day.Add(time.Duration(p.Close) * time.Minute)
		if p.Close <= p.Open {
			closeAt = closeAt.Add(24 * time.Hour)
		}
		for t := open; !t.Add(dur).After(closeAt); t = t.Add(step) {
			end := t.Add(dur)
			if t.Before(earliest) || t.After(latest) || overlaps(t, end, busy) {
				continue
			}
			out = append(out, Slot{Start: t, End: end})
		}
	}
	return out
}

func overlaps(start, end time.Time, busy []Interval) bool {
	for _, b := range busy {
		if start.Before(b.End) && end.After(b.Start) {
			return true
		}
	}
	return false
}

// busyBetween is MarketFlow's own scheduled meetings and time blocks plus the external calendar's
// busy times.
func (a *Availability) busyBetween(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]Interval, bool, error) {
	rows, err := a.db.ScheduledMeeting.Query().
		Where(scheduledmeeting.TenantID(tenantID), scheduledmeeting.StatusEQ(StatusScheduled),
			scheduledmeeting.ScheduledAtGTE(from), scheduledmeeting.ScheduledAtLT(to)).
		Select(scheduledmeeting.FieldScheduledAt, scheduledmeeting.FieldDurationMinutes).
		All(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("read meetings: %w", err)
	}
	busy := make([]Interval, 0, len(rows))
	for _, m := range rows {
		busy = append(busy, Interval{Start: m.ScheduledAt, End: m.ScheduledAt.Add(time.Duration(max(m.DurationMinutes, 1)) * time.Minute)})
	}
	busy = append(busy, blocksBetween(ctx, a.db, tenantID, from, to)...)
	if a.busy == nil {
		return busy, false, nil
	}
	ext, err := a.busy.Busy(ctx, tenantID, from, to)
	switch {
	case errors.Is(err, ErrCalendarNotConnected):
		return busy, false, nil
	case err != nil:
		// Without the calendar a booking could land on a busy time: refuse rather than guess.
		return nil, false, fmt.Errorf("read calendar: %w", err)
	}
	return append(busy, ext...), true, nil
}

// SlotOpen reports whether start is still a bookable slot for the reason (checked again at booking).
func (a *Availability) SlotOpen(ctx context.Context, tenantID uuid.UUID, start time.Time, reasonKey string) (bool, *DayPlan, error) {
	loc := sharedcache.TimezoneLocation("")
	if a.hours != nil {
		if _, l := a.hours(ctx, tenantID); l != nil {
			loc = l
		}
	}
	day := start.In(loc).Format("2006-01-02")
	prev := start.In(loc).AddDate(0, 0, -1).Format("2006-01-02") // an overnight period starts the day before
	plan, err := a.Plan(ctx, tenantID, prev, day, reasonKey)
	if err != nil {
		return false, nil, err
	}
	for _, d := range []string{prev, day} {
		for _, s := range plan.Slots[d] {
			if s.Start.Equal(start) {
				return true, plan, nil
			}
		}
	}
	return false, plan, nil
}
