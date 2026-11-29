package meetings

import (
	"testing"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
)

func clock(day time.Time, hh, mm int) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), hh, mm, 0, 0, day.Location())
}

// The owner's example (2026-11-29): 60-minute meetings, a 30-minute gap, starts every 30 minutes.
// With 11:00 to 12:00 booked, 10:30 to 12:00 and the 12:00 start are blocked and 12:30 is next.
func TestFitSlotsBufferAroundABooking(t *testing.T) {
	nbo := sharedcache.TimezoneLocation("Africa/Nairobi")
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, nbo) // a Tuesday
	booked := Interval{Start: clock(day, 11, 0), End: clock(day, 12, 0)}
	buffer := 30 * time.Minute
	busy := []Interval{{Start: booked.Start.Add(-buffer), End: booked.End.Add(buffer)}}
	periods := []sharedcache.OpeningPeriod{{Open: 9 * 60, Close: 17 * 60}}
	slots := fitSlots(day, periods, busy, time.Hour, 30*time.Minute, day.Add(-time.Hour), day.AddDate(0, 1, 0))

	var starts []string
	for _, s := range slots {
		starts = append(starts, s.Start.Format("15:04"))
	}
	want := []string{"09:00", "09:30", "12:30", "13:00", "13:30", "14:00", "14:30", "15:00", "15:30", "16:00"}
	if len(starts) != len(want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
	for i := range want {
		if starts[i] != want[i] {
			t.Fatalf("starts = %v, want %v", starts, want)
		}
	}
}

// Notice and horizon cut the day; a meeting must end by closing time.
func TestFitSlotsNoticeHorizonAndClosing(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	periods := []sharedcache.OpeningPeriod{{Open: 9 * 60, Close: 12 * 60}}
	slots := fitSlots(day, periods, nil, time.Hour, time.Hour, clock(day, 10, 0), clock(day, 10, 30))
	if len(slots) != 1 || slots[0].Start.Format("15:04") != "10:00" {
		t.Fatalf("slots = %v", slots)
	}
	if s := fitSlots(day, periods, nil, 4*time.Hour, time.Hour, day, day.AddDate(0, 0, 1)); len(s) != 0 {
		t.Fatalf("a meeting longer than the opening must not fit: %v", s)
	}
}

// Hours: the business's own override wins for its weekdays (an empty day is closed), then the SSO
// opening hours, then weekdays 09:00 to 17:00.
func TestPeriodsFor(t *testing.T) {
	tue := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sat := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	sso := sharedcache.OpeningHours{"tuesday": {{Open: 8 * 60, Close: 20 * 60}}, "saturday": {{Open: 10 * 60, Close: 14 * 60}}}
	set := BookingSettings{HoursOverride: map[string][]map[string]string{"saturday": {}}}
	if p := periodsFor(tue, set.overrideHours(), sso); len(p) != 1 || p[0].Open != 8*60 {
		t.Fatalf("tuesday from SSO: %v", p)
	}
	if p := periodsFor(sat, set.overrideHours(), sso); len(p) != 0 {
		t.Fatalf("saturday closed by override: %v", p)
	}
	if p := periodsFor(sat, nil, nil); len(p) != 0 {
		t.Fatalf("default has no saturday: %v", p)
	}
	if p := periodsFor(tue, nil, nil); len(p) != 1 || p[0].Open != 9*60 || p[0].Close != 17*60 {
		t.Fatalf("default tuesday: %v", p)
	}
}

func TestBookingSettingsValidate(t *testing.T) {
	ok := BookingSettings{DurationMinutes: 60, BufferMinutes: 30, ClosedDates: []string{"2026-12-25"},
		HoursOverride: map[string][]map[string]string{"monday": {{"open": "09:00", "close": "13:00"}}, "sunday": {}},
		Reasons:       []BookingReason{{Label: "POS demo"}, {Label: "ERP demo", DurationMinutes: 90}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if ok.Reasons[0].Key != "pos_demo" || ok.Reasons[1].Key != "erp_demo" {
		t.Fatalf("keys = %q %q", ok.Reasons[0].Key, ok.Reasons[1].Key)
	}
	for name, s := range map[string]BookingSettings{
		"short":     {DurationMinutes: 5},
		"date":      {ClosedDates: []string{"25/12/2026"}},
		"weekday":   {HoursOverride: map[string][]map[string]string{"funday": {}}},
		"clock":     {HoursOverride: map[string][]map[string]string{"monday": {{"open": "9am", "close": "5pm"}}}},
		"duplicate": {Reasons: []BookingReason{{Label: "Demo"}, {Label: "demo"}}},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
