package contacts

import (
	"encoding/json"
	"testing"
	"time"
)

func intPtr(n int) *int { return &n }

func TestValidateBirthday(t *testing.T) {
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		month, day int
		year       *int
		ok         bool
	}{
		{"day and month", 3, 14, nil, true},
		{"29 February without a year", 2, 29, nil, true},
		{"29 February in a leap year", 2, 29, intPtr(2000), true},
		{"29 February in a common year", 2, 29, intPtr(1999), false},
		{"30 February", 2, 30, nil, false},
		{"31 April", 4, 31, nil, false},
		{"month 0", 0, 1, nil, false},
		{"month 13", 13, 1, nil, false},
		{"day 0", 1, 0, nil, false},
		{"year 1900", 1, 1, intPtr(1900), true},
		{"year 1899", 12, 31, intPtr(1899), false},
		{"today", 12, 14, intPtr(2026), true},
		{"tomorrow", 12, 15, intPtr(2026), false},
		{"next year", 1, 1, intPtr(2027), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateBirthday(tc.month, tc.day, tc.year, now)
			if (err == nil) != tc.ok {
				t.Fatalf("ValidateBirthday(%d, %d, %v) = %v, want ok=%v", tc.month, tc.day, tc.year, err, tc.ok)
			}
		})
	}
}

func TestParseBirthday(t *testing.T) {
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		in      string
		want    string // Display(), "" when the input must fail
		month   int
		day     int
		hasYear bool
	}{
		{"14/03", "14/03", 3, 14, false},
		{"4/3", "04/03", 3, 4, false},
		{" 29/02 ", "29/02", 2, 29, false},
		{"14/03/1990", "14/03/1990", 3, 14, true},
		{"1990-03-14", "14/03/1990", 3, 14, true},
		{"1990-03-14T00:00:00Z", "14/03/1990", 3, 14, true},
		{"03-14", "14/03", 3, 14, false},
		{"12-25", "25/12", 12, 25, false},
		{"31/02", "", 0, 0, false},
		{"14/13", "", 0, 0, false},
		{"29/02/2023", "", 0, 0, false},
		{"14/03/2099", "", 0, 0, false},
		{"14/03/1850", "", 0, 0, false},
		{"14.03", "", 0, 0, false},
		{"March 14", "", 0, 0, false},
		{"", "", 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			b, err := ParseBirthday(tc.in, now)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("ParseBirthday(%q) = %+v, want an error", tc.in, b)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseBirthday(%q): %v", tc.in, err)
			}
			if b.Display() != tc.want || b.Month != tc.month || b.Day != tc.day || (b.Year != nil) != tc.hasYear {
				t.Fatalf("ParseBirthday(%q) = %+v (%s), want %s", tc.in, b, b.Display(), tc.want)
			}
		})
	}
}

func TestBirthdayFieldJSON(t *testing.T) {
	type req struct {
		Birthday BirthdayField `json:"birthday"`
	}
	cases := []struct {
		body             string
		present, cleared bool
		display          string
		bad              bool
	}{
		{`{}`, false, false, "", false},
		{`{"birthday":null}`, true, true, "", false},
		{`{"birthday":""}`, true, true, "", false},
		{`{"birthday":"14/03"}`, true, false, "14/03", false},
		{`{"birthday":{"month":3,"day":14}}`, true, false, "14/03", false},
		{`{"birthday":{"month":3,"day":14,"year":1990}}`, true, false, "14/03/1990", false},
		{`{"birthday":{"month":3,"day":14,"year":0}}`, true, false, "14/03", false},
		{`{"birthday":{"month":2,"day":30}}`, true, false, "", true},
		{`{"birthday":"not a date"}`, true, false, "", true},
		{`{"birthday":42}`, true, false, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			var r req
			if err := json.Unmarshal([]byte(tc.body), &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			f := r.Birthday
			if f.Present != tc.present || (f.Err != nil) != tc.bad {
				t.Fatalf("got %+v, want present=%v bad=%v", f, tc.present, tc.bad)
			}
			if tc.bad {
				return
			}
			b, clear := birthdayUpdate(f)
			if clear != tc.cleared {
				t.Fatalf("clear = %v, want %v", clear, tc.cleared)
			}
			if tc.display != "" && (b == nil || b.Display() != tc.display) {
				t.Fatalf("birthday = %+v, want %s", b, tc.display)
			}
		})
	}
}
