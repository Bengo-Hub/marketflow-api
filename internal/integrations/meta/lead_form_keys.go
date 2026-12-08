package meta

import (
	"fmt"
	"strings"
)

// standardKeys are the field names Meta uses in a lead's field_data for its prefilled question
// types. A form question's key becomes its field_data name, so a standard question keeps the
// standard name and the lead enricher reads it as the person's name, email or phone. Forms made
// before 2026-12-08 used question1, question2, ... (decision 281).
var standardKeys = map[string]string{
	"FULL_NAME":    "full_name",
	"FIRST_NAME":   "first_name",
	"LAST_NAME":    "last_name",
	"EMAIL":        "email",
	"PHONE":        "phone_number",
	"CITY":         "city",
	"COMPANY_NAME": "company_name",
	"JOB_TITLE":    "job_title",
}

// questionKey is the key of the form's i-th question of type q.
func questionKey(q string, i int) string {
	if k, ok := standardKeys[strings.ToUpper(q)]; ok {
		return k
	}
	return fmt.Sprintf("question%d", i+1)
}
