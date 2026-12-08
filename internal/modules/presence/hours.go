package presence

import (
	"fmt"
	"sort"
	"strings"

	sharedcache "github.com/Bengo-Hub/cache"
)

// Opening hours in three shapes: auth-api's (sharedcache.OpeningHours, minutes after midnight per
// weekday), Facebook's ({day}_{1|2}_{open|close}: "HH:MM", at most two ranges a day) and Google
// Business Profile's (periods with openDay, openTime, closeDay, closeTime). Each is turned into one
// canonical text so the drift check compares like with like: "mon 08:00-17:00; tue closed; ...".

var weekdays = []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

func short(day string) string { return day[:3] }

func clock(min int) string {
	if min < 0 {
		min = 0
	}
	return fmt.Sprintf("%02d:%02d", min/60, min%60)
}

// HoursText is the canonical text of auth-api's hours; "" when none are set (always open).
func HoursText(h sharedcache.OpeningHours) string {
	if h == nil {
		return ""
	}
	days := make([]string, 0, 7)
	for _, d := range weekdays {
		ps := h[d]
		if len(ps) == 0 {
			days = append(days, short(d)+" closed")
			continue
		}
		sort.Slice(ps, func(i, j int) bool { return ps[i].Open < ps[j].Open })
		rs := make([]string, 0, len(ps))
		for _, p := range ps {
			rs = append(rs, clock(p.Open)+"-"+clock(p.Close))
		}
		days = append(days, short(d)+" "+strings.Join(rs, ", "))
	}
	return strings.Join(days, "; ")
}

// FacebookHours is the Page's hours map for auth-api's hours; a day takes its first two ranges.
func FacebookHours(h sharedcache.OpeningHours) map[string]string {
	out := map[string]string{}
	for _, d := range weekdays {
		ps := h[d]
		sort.Slice(ps, func(i, j int) bool { return ps[i].Open < ps[j].Open })
		for i, p := range ps {
			if i == 2 {
				break
			}
			key := fmt.Sprintf("%s_%d_", short(d), i+1)
			out[key+"open"], out[key+"close"] = clock(p.Open), clock(p.Close)
		}
	}
	return out
}

// FacebookHoursText is the canonical text of a Page's hours; "" when the Page has none.
func FacebookHoursText(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	h := sharedcache.OpeningHours{}
	for _, d := range weekdays {
		for n := 1; n <= 2; n++ {
			key := fmt.Sprintf("%s_%d_", short(d), n)
			o, c := sharedcache.ParseClock(m[key+"open"]), sharedcache.ParseClock(m[key+"close"])
			if o >= 0 && c >= 0 {
				h[d] = append(h[d], sharedcache.OpeningPeriod{Open: o, Close: c})
			}
		}
	}
	return HoursText(h)
}

// GoogleTime is a Business Profile TimeOfDay.
type GoogleTime struct {
	Hours   int `json:"hours,omitempty"`
	Minutes int `json:"minutes,omitempty"`
}

// GooglePeriod is a Business Profile TimePeriod.
type GooglePeriod struct {
	OpenDay   string     `json:"openDay"`
	OpenTime  GoogleTime `json:"openTime"`
	CloseDay  string     `json:"closeDay"`
	CloseTime GoogleTime `json:"closeTime"`
}

// GooglePeriods are the Business Profile periods for auth-api's hours. A range that closes at or
// before it opens runs into the next day.
func GooglePeriods(h sharedcache.OpeningHours) []GooglePeriod {
	var out []GooglePeriod
	for i, d := range weekdays {
		for _, p := range h[d] {
			closeDay := d
			if p.Close <= p.Open {
				closeDay = weekdays[(i+1)%7]
			}
			out = append(out, GooglePeriod{OpenDay: strings.ToUpper(d), OpenTime: GoogleTime{p.Open / 60, p.Open % 60},
				CloseDay: strings.ToUpper(closeDay), CloseTime: GoogleTime{p.Close / 60, p.Close % 60}})
		}
	}
	return out
}

// GoogleHoursText is the canonical text of Business Profile periods; "" when there are none.
func GoogleHoursText(ps []GooglePeriod) string {
	if len(ps) == 0 {
		return ""
	}
	h := sharedcache.OpeningHours{}
	for _, p := range ps {
		d := strings.ToLower(p.OpenDay)
		h[d] = append(h[d], sharedcache.OpeningPeriod{Open: p.OpenTime.Hours*60 + p.OpenTime.Minutes,
			Close: p.CloseTime.Hours*60 + p.CloseTime.Minutes})
	}
	return HoursText(h)
}
