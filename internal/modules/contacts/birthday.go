package contacts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// MinBirthYear is the earliest birth year a contact may carry.
const MinBirthYear = 1900

// Birthday is a contact's birthday. Month and day are required; the year is optional.
type Birthday struct {
	Month int  `json:"month"`
	Day   int  `json:"day"`
	Year  *int `json:"year,omitempty"`
}

// BirthdayView is the birthday as the API returns it, with a DD/MM or DD/MM/YYYY display string.
type BirthdayView struct {
	Month   int    `json:"month"`
	Day     int    `json:"day"`
	Year    *int   `json:"year,omitempty"`
	Display string `json:"display"`
}

// daysInMonth is the most days a month can have in any year, so 29 February is allowed when the
// year is unknown.
var daysInMonth = [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

func isLeap(y int) bool { return y%4 == 0 && (y%100 != 0 || y%400 == 0) }

// ValidateBirthday checks a birthday: month 1 to 12, a day that exists in that month (29 February
// allowed), and when a year is given it is from MinBirthYear on, a leap year for 29 February, and
// the full date is not after today.
func ValidateBirthday(month, day int, year *int, now time.Time) error {
	if month < 1 || month > 12 {
		return fmt.Errorf("birthday month must be 1 to 12, got %d", month)
	}
	if day < 1 || day > daysInMonth[month] {
		return fmt.Errorf("birthday day %d does not exist in month %d", day, month)
	}
	if year == nil {
		return nil
	}
	y := *year
	if y < MinBirthYear {
		return fmt.Errorf("birth year must be %d or later, got %d", MinBirthYear, y)
	}
	if month == 2 && day == 29 && !isLeap(y) {
		return fmt.Errorf("29 February does not exist in %d", y)
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if time.Date(y, time.Month(month), day, 0, 0, 0, 0, time.UTC).After(today) {
		return errors.New("birthday cannot be in the future")
	}
	return nil
}

// Validate checks the birthday with ValidateBirthday.
func (b Birthday) Validate(now time.Time) error { return ValidateBirthday(b.Month, b.Day, b.Year, now) }

// Display formats the birthday as DD/MM, or DD/MM/YYYY when the year is known.
func (b Birthday) Display() string {
	if b.Year != nil {
		return fmt.Sprintf("%02d/%02d/%04d", b.Day, b.Month, *b.Year)
	}
	return fmt.Sprintf("%02d/%02d", b.Day, b.Month)
}

var (
	reDayMonth     = regexp.MustCompile(`^(\d{1,2})/(\d{1,2})$`)
	reDayMonthYear = regexp.MustCompile(`^(\d{1,2})/(\d{1,2})/(\d{4})$`)
	reISODate      = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})$`)
	reMonthDay     = regexp.MustCompile(`^(\d{1,2})-(\d{1,2})$`)
)

// ParseBirthday reads a birthday written as DD/MM, DD/MM/YYYY, YYYY-MM-DD or MM-DD. An ISO
// timestamp (a spreadsheet date cell) is read by its date part. The result is validated.
func ParseBirthday(s string, now time.Time) (*Birthday, error) {
	s = strings.TrimSpace(s)
	if len(s) > 10 && (s[10] == 'T' || s[10] == ' ') && reISODate.MatchString(s[:10]) {
		s = s[:10]
	}
	atoi := func(v string) int { n, _ := strconv.Atoi(v); return n }
	var b Birthday
	switch {
	case reDayMonth.MatchString(s):
		m := reDayMonth.FindStringSubmatch(s)
		b = Birthday{Day: atoi(m[1]), Month: atoi(m[2])}
	case reDayMonthYear.MatchString(s):
		m := reDayMonthYear.FindStringSubmatch(s)
		y := atoi(m[3])
		b = Birthday{Day: atoi(m[1]), Month: atoi(m[2]), Year: &y}
	case reISODate.MatchString(s):
		m := reISODate.FindStringSubmatch(s)
		y := atoi(m[1])
		b = Birthday{Year: &y, Month: atoi(m[2]), Day: atoi(m[3])}
	case reMonthDay.MatchString(s):
		m := reMonthDay.FindStringSubmatch(s)
		b = Birthday{Month: atoi(m[1]), Day: atoi(m[2])}
	default:
		return nil, fmt.Errorf("birthday %q is not DD/MM, DD/MM/YYYY, YYYY-MM-DD or MM-DD", s)
	}
	if err := b.Validate(now); err != nil {
		return nil, err
	}
	return &b, nil
}

// BirthdayField is the optional "birthday" key of a request. It takes an object
// {"month","day","year"}, or a string in any format ParseBirthday reads. null, "" or an object
// with no month and day clears the birthday. An invalid value leaves Err set so the handler can
// answer 400 invalid_birthday with the reason.
type BirthdayField struct {
	Present bool
	Value   *Birthday
	Err     error
}

// UnmarshalJSON implements json.Unmarshaler.
func (f *BirthdayField) UnmarshalJSON(data []byte) error {
	f.Present = true
	f.Value, f.Err = nil, nil
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	now := time.Now()
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			f.Err = errors.New("birthday must be a string or an object with month and day")
			return nil
		}
		if strings.TrimSpace(s) == "" {
			return nil
		}
		f.Value, f.Err = ParseBirthday(s, now)
		return nil
	}
	var raw struct {
		Month int  `json:"month"`
		Day   int  `json:"day"`
		Year  *int `json:"year"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		f.Err = errors.New("birthday must be a string or an object with month and day")
		return nil
	}
	if raw.Year != nil && *raw.Year == 0 {
		raw.Year = nil
	}
	if raw.Month == 0 && raw.Day == 0 && raw.Year == nil {
		return nil
	}
	b := Birthday{Month: raw.Month, Day: raw.Day, Year: raw.Year}
	if f.Err = b.Validate(now); f.Err == nil {
		f.Value = &b
	}
	return nil
}

// birthdayOf reads a contact's birthday, or nil when it has none.
func birthdayOf(c *ent.Contact) *Birthday {
	if c == nil || c.BirthMonth == nil || c.BirthDay == nil {
		return nil
	}
	return &Birthday{Month: *c.BirthMonth, Day: *c.BirthDay, Year: c.BirthYear}
}

// birthdayView is the contact's birthday for a response, or nil when it has none.
func birthdayView(c *ent.Contact) *BirthdayView {
	b := birthdayOf(c)
	if b == nil {
		return nil
	}
	return &BirthdayView{Month: b.Month, Day: b.Day, Year: b.Year, Display: b.Display()}
}

// ContactView is a contact as the API returns it: every contact field plus "birthday". The two
// subscribed fields say whether the person gets news and offers (marketing.go). MarketingBasis says
// why, and tells a customer who only gets greetings ("default") from one who gets nothing.
type ContactView struct {
	*ent.Contact
	Birthday        *BirthdayView     `json:"birthday"`
	SubscribedEmail bool              `json:"subscribed_email"`
	SubscribedSMS   bool              `json:"subscribed_sms"`
	MarketingBasis  map[string]string `json:"marketing_basis"`
}

func contactView(c *ent.Contact, defaultOn bool) ContactView {
	mail, phone := MarketingOf(c, defaultOn)
	return ContactView{Contact: c, Birthday: birthdayView(c), SubscribedEmail: mail.Offers, SubscribedSMS: phone.Offers,
		MarketingBasis: map[string]string{"email": mail.Basis, "phone": phone.Basis}}
}

func contactViews(rows []*ent.Contact, defaultOn bool) []ContactView {
	out := make([]ContactView, len(rows))
	for i, c := range rows {
		out[i] = contactView(c, defaultOn)
	}
	return out
}
