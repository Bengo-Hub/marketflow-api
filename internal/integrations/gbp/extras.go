package gbp

import (
	"encoding/json"
	"strings"
	"time"
)

// The full location MarketFlow reads before an update. Google replaces special hours, services
// and phone numbers whole, so what the profile already has is merged in and nothing a person set
// in Google is dropped (rules carried over from ordering's 2026-12-16 version).

type gDate struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}

type specialPeriod struct {
	StartDate gDate      `json:"startDate"`
	OpenTime  *TimeOfDay `json:"openTime,omitempty"`
	EndDate   *gDate     `json:"endDate,omitempty"`
	CloseTime *TimeOfDay `json:"closeTime,omitempty"`
	Closed    bool       `json:"closed,omitempty"`
}

type category struct {
	Name         string `json:"name"`
	DisplayName  string `json:"displayName,omitempty"`
	ServiceTypes []struct {
		ID          string `json:"serviceTypeId"`
		DisplayName string `json:"displayName"`
	} `json:"serviceTypes,omitempty"`
}

type serviceItem struct {
	Price      json.RawMessage `json:"price,omitempty"`
	Structured *struct {
		ServiceTypeID string `json:"serviceTypeId"`
		Description   string `json:"description,omitempty"`
	} `json:"structuredServiceItem,omitempty"`
	FreeForm *struct {
		Category string `json:"category"`
		Label    struct {
			DisplayName  string `json:"displayName"`
			Description  string `json:"description,omitempty"`
			LanguageCode string `json:"languageCode,omitempty"`
		} `json:"label"`
	} `json:"freeFormServiceItem,omitempty"`
}

// details is the part of a Business Information location an update needs.
type details struct {
	RegularHours *struct {
		Periods []TimePeriod `json:"periods"`
	} `json:"regularHours,omitempty"`
	PhoneNumbers *struct {
		PrimaryPhone     string   `json:"primaryPhone,omitempty"`
		AdditionalPhones []string `json:"additionalPhones,omitempty"`
	} `json:"phoneNumbers,omitempty"`
	SpecialHours *struct {
		Periods []specialPeriod `json:"specialHourPeriods"`
	} `json:"specialHours,omitempty"`
	Categories *struct {
		Primary    category   `json:"primaryCategory"`
		Additional []category `json:"additionalCategories,omitempty"`
	} `json:"categories,omitempty"`
	ServiceItems []serviceItem `json:"serviceItems,omitempty"`
	Metadata     struct {
		CanModifyServiceList bool `json:"canModifyServiceList,omitempty"`
	} `json:"metadata"`
}

// Google's advice for free-form services and its limit for its own service types.
const (
	maxServices         = 100
	maxServiceName      = 140
	maxServiceDescribed = 250
)

var weekDays = map[string]bool{"MONDAY": true, "TUESDAY": true, "WEDNESDAY": true, "THURSDAY": true, "FRIDAY": true, "SATURDAY": true, "SUNDAY": true}

func toSpecialPeriods(in []SpecialDay) ([]specialPeriod, error) {
	out := make([]specialPeriod, 0, len(in))
	for _, d := range in {
		day, err := time.Parse("2006-01-02", d.Date)
		if err != nil {
			return nil, invalid("special_hours.date must look like 2026-12-25")
		}
		p := specialPeriod{StartDate: gDate{day.Year(), int(day.Month()), day.Day()}, Closed: d.Closed}
		if !d.Closed {
			open, oerr := time.Parse("15:04", d.Open)
			shut, cerr := time.Parse("15:04", d.Close)
			if oerr != nil || cerr != nil || !shut.After(open) {
				return nil, invalid("special_hours needs open and close times like 09:00, or closed")
			}
			end := p.StartDate
			p.EndDate = &end
			p.OpenTime = &TimeOfDay{Hours: open.Hour(), Minutes: open.Minute()}
			p.CloseTime = &TimeOfDay{Hours: shut.Hour(), Minutes: shut.Minute()}
		}
		out = append(out, p)
	}
	return out, nil
}

// mergeSpecial keeps the profile's other dates and leaves out those already past.
func mergeSpecial(current details, days []specialPeriod, now time.Time) []specialPeriod {
	out := append([]specialPeriod{}, days...)
	if current.SpecialHours == nil {
		return out
	}
	set := map[gDate]bool{}
	for _, d := range days {
		set[d.StartDate] = true
	}
	cutoff := now.UTC().AddDate(0, 0, -2)
	for _, p := range current.SpecialHours.Periods {
		day := time.Date(p.StartDate.Year, time.Month(p.StartDate.Month), p.StartDate.Day, 0, 0, 0, 0, time.UTC)
		if !set[p.StartDate] && day.After(cutoff) {
			out = append(out, p)
		}
	}
	return out
}

func checkServices(in []ServiceInput) error {
	if len(in) > maxServices {
		return invalid("at most %d services", maxServices)
	}
	for _, v := range in {
		if n := len([]rune(strings.TrimSpace(v.Name))); n == 0 || n > maxServiceName {
			return invalid("a service name has 1 to %d characters", maxServiceName)
		}
		if len([]rune(strings.TrimSpace(v.Description))) > maxServiceDescribed {
			return invalid("a service description is at most %d characters", maxServiceDescribed)
		}
	}
	return nil
}

func serviceKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// mergeServices adds the services the profile does not list yet. A name Google knows for the
// profile's categories goes in as Google's own type, anything else as a free-form service under
// the primary category.
func mergeServices(current details, in []ServiceInput) ([]serviceItem, error) {
	if !current.Metadata.CanModifyServiceList {
		return nil, invalid("Google does not allow services on this profile")
	}
	if current.Categories == nil || current.Categories.Primary.Name == "" {
		return nil, invalid("the profile needs a primary category before services")
	}
	types, names := map[string]string{}, map[string]string{}
	for _, c := range append([]category{current.Categories.Primary}, current.Categories.Additional...) {
		for _, t := range c.ServiceTypes {
			types[serviceKey(t.DisplayName)], names[t.ID] = t.ID, serviceKey(t.DisplayName)
		}
	}
	out := append([]serviceItem{}, current.ServiceItems...)
	have := map[string]bool{}
	for _, it := range out {
		switch {
		case it.Structured != nil:
			have[names[it.Structured.ServiceTypeID]] = true
		case it.FreeForm != nil:
			have[serviceKey(it.FreeForm.Label.DisplayName)] = true
		}
	}
	for _, v := range in {
		k := serviceKey(v.Name)
		if have[k] {
			continue
		}
		have[k] = true
		var it serviceItem
		if id := types[k]; id != "" {
			it.Structured = &struct {
				ServiceTypeID string `json:"serviceTypeId"`
				Description   string `json:"description,omitempty"`
			}{ServiceTypeID: id, Description: strings.TrimSpace(v.Description)}
		} else {
			it.FreeForm = &struct {
				Category string `json:"category"`
				Label    struct {
					DisplayName  string `json:"displayName"`
					Description  string `json:"description,omitempty"`
					LanguageCode string `json:"languageCode,omitempty"`
				} `json:"label"`
			}{Category: current.Categories.Primary.Name}
			it.FreeForm.Label.DisplayName = strings.TrimSpace(v.Name)
			it.FreeForm.Label.Description = strings.TrimSpace(v.Description)
		}
		out = append(out, it)
	}
	return out, nil
}
