package presence

import (
	"sort"
	"strings"
	"time"
)

// Holiday is a public holiday the business should confirm its hours for.
type Holiday struct {
	Date string `json:"date"` // YYYY-MM-DD
	Name string `json:"name"`
}

// kenyaFixed are Kenya's public holidays on a fixed date. Eid follows the moon and is announced
// each year, so it is not listed; a person sets those hours on the profile.
var kenyaFixed = []struct {
	month time.Month
	day   int
	name  string
}{
	{time.January, 1, "New Year's Day"}, {time.May, 1, "Labour Day"}, {time.June, 1, "Madaraka Day"},
	{time.October, 10, "Mazingira Day"}, {time.October, 20, "Mashujaa Day"}, {time.December, 12, "Jamhuri Day"},
	{time.December, 25, "Christmas Day"}, {time.December, 26, "Boxing Day"},
}

// UpcomingHolidays are the country's holidays from today to days ahead; none for a country without
// a list here.
func UpcomingHolidays(country string, now time.Time, days int) []Holiday {
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "KE", "KEN", "KENYA":
	default:
		return []Holiday{}
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	end := today.AddDate(0, 0, days)
	out := []Holiday{}
	add := func(d time.Time, name string) {
		if !d.Before(today) && !d.After(end) {
			out = append(out, Holiday{Date: d.Format(time.DateOnly), Name: name})
		}
	}
	for _, y := range []int{today.Year(), today.Year() + 1} {
		for _, h := range kenyaFixed {
			add(time.Date(y, h.month, h.day, 0, 0, 0, 0, time.UTC), h.name)
		}
		e := easter(y)
		add(e.AddDate(0, 0, -2), "Good Friday")
		add(e.AddDate(0, 0, 1), "Easter Monday")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

// easter is Easter Sunday of a year in the Gregorian calendar (the anonymous algorithm).
func easter(y int) time.Time {
	a, b, c := y%19, y/100, y%100
	d, e := b/4, b%4
	g := (8*b + 13) / 25
	h := (19*a + b - d - g + 15) % 30
	i, k := c/4, c%4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 19*l) / 433
	month := (h + l - 7*m + 90) / 25
	day := (h + l - 7*m + 33*month + 19) % 32
	return time.Date(y, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}
