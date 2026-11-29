package meetings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Booking settings (owner 2026-11-29): when a business can be booked and what for. The numbers
// default to the platform's service config (booking.duration, booking.buffer, booking.step,
// booking.min_notice, booking.max_ahead) and a business overrides them, with its closed dates,
// per-day hours and booking reasons, in its own metadata under "booking" (Settings > Booking).
// Bookable hours otherwise follow the business's opening hours in the SSO.

// metaBooking is the tenant metadata key holding a business's booking settings.
const metaBooking = "booking"

// Limits on what a business can save.
const (
	maxBookingReasons  = 20
	maxClosedDates     = 366
	maxReasonLabel     = 80
	maxReasonText      = 300
	minBookingMinutes  = 15
	maxBookingMinutes  = 240
	maxBufferMinutes   = 120
	maxNoticeHours     = 24 * 14
	maxDaysAheadLimit  = 365
	defaultReasonKey   = "intro_call"
	defaultReasonLabel = "Introduction call"
)

// BookingReason is one thing a visitor can book a call about.
type BookingReason struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	// DurationMinutes overrides the business's meeting length for this reason; 0 keeps it.
	DurationMinutes int `json:"duration_minutes,omitempty"`
}

// BookingSettings is a business's booking setup. Zero numbers mean the platform default.
type BookingSettings struct {
	DurationMinutes int `json:"duration_minutes,omitempty"`
	BufferMinutes   int `json:"buffer_minutes,omitempty"`
	StepMinutes     int `json:"step_minutes,omitempty"`
	MinNoticeHours  int `json:"min_notice_hours,omitempty"`
	MaxDaysAhead    int `json:"max_days_ahead,omitempty"`
	// ClosedDates are YYYY-MM-DD days nobody can book (holidays, leave).
	ClosedDates []string `json:"closed_dates,omitempty"`
	// HoursOverride replaces the SSO opening hours for the weekdays it names, in the same shape
	// ({"monday":[{"open":"09:00","close":"17:00"}]}); a named day with no periods is closed.
	HoursOverride map[string][]map[string]string `json:"hours_override,omitempty"`
	Reasons       []BookingReason                `json:"reasons,omitempty"`
	// BufferSet says the business chose its buffer, so 0 means no gap rather than the default.
	BufferSet bool `json:"buffer_set,omitempty"`
}

// defaultBookingSettings are the platform's numbers (service config, else 60 + 30 minutes, 30
// minute starts, 2 hours' notice, 60 days ahead).
func defaultBookingSettings(ctx context.Context, db *ent.Client) BookingSettings {
	mins := func(key string, fallback, lo, hi time.Duration) int {
		return int(svcconfig.Duration(ctx, db, uuid.Nil, key, fallback, lo, hi) / time.Minute)
	}
	return BookingSettings{
		DurationMinutes: mins("booking.duration", 60*time.Minute, minBookingMinutes*time.Minute, maxBookingMinutes*time.Minute),
		BufferMinutes:   mins("booking.buffer", 30*time.Minute, 0, maxBufferMinutes*time.Minute),
		StepMinutes:     mins("booking.step", 30*time.Minute, 5*time.Minute, 4*time.Hour),
		MinNoticeHours:  mins("booking.min_notice", 2*time.Hour, 0, maxNoticeHours*time.Hour) / 60,
		MaxDaysAhead:    mins("booking.max_ahead", 60*24*time.Hour, 24*time.Hour, maxDaysAheadLimit*24*time.Hour) / (60 * 24),
	}
}

// LoadBookingSettings is the business's settings over the platform defaults. The result always
// has its numbers set and at least one reason.
func LoadBookingSettings(ctx context.Context, db *ent.Client, tenantID uuid.UUID) BookingSettings {
	out := defaultBookingSettings(ctx, db)
	if t, err := db.Tenant.Get(ctx, tenantID); err == nil {
		if raw, ok := t.Metadata[metaBooking]; ok {
			var own BookingSettings
			if b, err := json.Marshal(raw); err == nil && json.Unmarshal(b, &own) == nil {
				out = merge(out, own)
			}
		}
	}
	if len(out.Reasons) == 0 {
		out.Reasons = []BookingReason{{Key: defaultReasonKey, Label: defaultReasonLabel}}
	}
	return out
}

func merge(base, own BookingSettings) BookingSettings {
	if own.DurationMinutes > 0 {
		base.DurationMinutes = own.DurationMinutes
	}
	if own.BufferSet || own.BufferMinutes > 0 {
		base.BufferMinutes, base.BufferSet = own.BufferMinutes, true
	}
	if own.StepMinutes > 0 {
		base.StepMinutes = own.StepMinutes
	}
	if own.MinNoticeHours > 0 {
		base.MinNoticeHours = own.MinNoticeHours
	}
	if own.MaxDaysAhead > 0 {
		base.MaxDaysAhead = own.MaxDaysAhead
	}
	base.ClosedDates, base.HoursOverride, base.Reasons = own.ClosedDates, own.HoursOverride, own.Reasons
	return base
}

// ErrInvalidBookingSettings wraps what is wrong with a business's settings, for the owner.
var ErrInvalidBookingSettings = errors.New("invalid booking settings")

var reasonKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,39}$`)

// Validate checks a business's settings before they are saved, and tidies the reasons.
func (s *BookingSettings) Validate() error {
	bad := func(msg string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalidBookingSettings, fmt.Sprintf(msg, a...)) }
	if s.DurationMinutes != 0 && (s.DurationMinutes < minBookingMinutes || s.DurationMinutes > maxBookingMinutes) {
		return bad("meeting length must be %d to %d minutes", minBookingMinutes, maxBookingMinutes)
	}
	if s.BufferMinutes < 0 || s.BufferMinutes > maxBufferMinutes {
		return bad("the gap between meetings must be 0 to %d minutes", maxBufferMinutes)
	}
	if s.StepMinutes != 0 && (s.StepMinutes < 5 || s.StepMinutes > 240) {
		return bad("start times must be 5 to 240 minutes apart")
	}
	if s.MinNoticeHours < 0 || s.MinNoticeHours > maxNoticeHours {
		return bad("notice must be 0 to %d hours", maxNoticeHours)
	}
	if s.MaxDaysAhead < 0 || s.MaxDaysAhead > maxDaysAheadLimit {
		return bad("bookings can open at most %d days ahead", maxDaysAheadLimit)
	}
	if len(s.ClosedDates) > maxClosedDates {
		return bad("at most %d closed dates", maxClosedDates)
	}
	for _, d := range s.ClosedDates {
		if _, err := time.Parse("2006-01-02", d); err != nil {
			return bad("closed date %q must be YYYY-MM-DD", d)
		}
	}
	for day, periods := range s.HoursOverride {
		if !isWeekdayName(day) {
			return bad("%q is not a weekday", day)
		}
		if len(periods) == 0 {
			continue // closed that day
		}
		parsed := sharedcache.ParseOpeningHours(map[string]any{day: anyPeriods(periods)})
		if parsed == nil || len(parsed[day]) != len(periods) {
			return bad("hours for %s must be a weekday with open and close times like 09:00", day)
		}
	}
	if len(s.Reasons) > maxBookingReasons {
		return bad("at most %d booking reasons", maxBookingReasons)
	}
	seen := map[string]bool{}
	for i := range s.Reasons {
		r := &s.Reasons[i]
		r.Label = strings.TrimSpace(r.Label)
		r.Description = strings.TrimSpace(r.Description)
		if r.Key == "" {
			r.Key = reasonKey(r.Label)
		}
		if r.Label == "" || len([]rune(r.Label)) > maxReasonLabel || !reasonKeyRe.MatchString(r.Key) || seen[r.Key] {
			return bad("each reason needs a name of at most %d characters, and names must differ", maxReasonLabel)
		}
		if len([]rune(r.Description)) > maxReasonText {
			return bad("a reason's description is at most %d characters", maxReasonText)
		}
		if r.DurationMinutes != 0 && (r.DurationMinutes < minBookingMinutes || r.DurationMinutes > maxBookingMinutes) {
			return bad("a reason's length must be %d to %d minutes", minBookingMinutes, maxBookingMinutes)
		}
		seen[r.Key] = true
	}
	return nil
}

// reasonKey makes a stable key from a label ("POS demo" -> "pos_demo").
func reasonKey(label string) string {
	var b strings.Builder
	under := false
	for _, r := range strings.ToLower(label) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			under = false
		case !under && b.Len() > 0:
			b.WriteByte('_')
			under = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	return strings.TrimRight(b.String(), "_")
}

func isWeekdayName(day string) bool {
	switch day {
	case "sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday":
		return true
	}
	return false
}

func anyPeriods(p []map[string]string) []any {
	out := make([]any, len(p))
	for i, m := range p {
		out[i] = map[string]any{"open": m["open"], "close": m["close"]}
	}
	return out
}

// SaveBookingSettings validates and stores a business's settings (one atomic metadata key write).
func SaveBookingSettings(ctx context.Context, db *ent.Client, tenantID uuid.UUID, s BookingSettings) (BookingSettings, error) {
	if err := s.Validate(); err != nil {
		return s, err
	}
	s.BufferSet = true
	if err := metastore.SetKeys(ctx, db, tenantID, map[string]any{metaBooking: s}); err != nil {
		return s, fmt.Errorf("save booking settings: %w", err)
	}
	return LoadBookingSettings(ctx, db, tenantID), nil
}

// Reason finds a reason by key; an unknown or empty key gets the first reason.
func (s BookingSettings) Reason(key string) BookingReason {
	for _, r := range s.Reasons {
		if r.Key == key {
			return r
		}
	}
	return s.Reasons[0]
}

// MinutesFor is the meeting length for a reason.
func (s BookingSettings) MinutesFor(r BookingReason) int {
	if r.DurationMinutes > 0 {
		return r.DurationMinutes
	}
	return s.DurationMinutes
}

// overrideHours parses HoursOverride with the SSO schedule's own reader; nil when none is set.
func (s BookingSettings) overrideHours() sharedcache.OpeningHours {
	if len(s.HoursOverride) == 0 {
		return nil
	}
	raw := map[string]any{}
	for day, p := range s.HoursOverride {
		raw[day] = anyPeriods(p)
	}
	h := sharedcache.ParseOpeningHours(raw)
	// A day named with no periods is closed: keep it present.
	for day, p := range s.HoursOverride {
		if len(p) == 0 && h != nil {
			h[day] = nil
		} else if len(p) == 0 {
			h = sharedcache.OpeningHours{day: nil}
		}
	}
	return h
}
