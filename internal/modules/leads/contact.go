package leads

import (
	"net/mail"
	"strings"

	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// Phone number AND email are required on every sign-up a person fills in (owner, 2026-12-01):
// the booking page, a call the assistant books, funnel forms (/f), the profile page form (/p) and
// the chat widget's lead, call and message forms. Those paths set CreateInput.RequireContact and
// Capture refuses a submission without both (400 from the handlers). Machine paths that cannot
// supply both (POS and ordering contact sync, CSV import, Meta and TikTok lead forms, Google lead
// forms, the social inbox, WhatsApp click-to-chat, manual entry) keep working; their lead is
// flagged metadata.missing_contact with what is missing, so the team sees whom to ask.

// MetaMissingContact is the lead metadata key listing the missing contact fields ("email", "phone").
const MetaMissingContact = "missing_contact"

// MetaWhatsAppPreselected marks a WhatsApp consent whose box was ticked when the form opened, so it
// can be shown later how the consent was given. MetaWhatsAppRefusedAt is when the person emptied
// that box: their own "no" to WhatsApp.
const (
	MetaWhatsAppPreselected = "whatsapp_consent_preselected"
	MetaWhatsAppRefusedAt   = contacts.WhatsAppRefusedKey
)

// ContactError is a sign-up refused for its contact details. Code is the API error code.
type ContactError struct {
	Code    string
	Message string
}

func (e *ContactError) Error() string { return e.Message }

// ValidPhone accepts a Kenyan or international number: digits with optional spaces, dashes, dots
// and brackets, and an optional leading +. A local number starting with 0 has 10 digits
// (0712 345 678, 0110 123 456); any other has 9 to 15 digits (E.164 allows 15).
func ValidPhone(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	plus := strings.HasPrefix(p, "+")
	if plus {
		p = p[1:]
	}
	digits := 0
	var first rune
	for _, r := range p {
		switch {
		case r >= '0' && r <= '9':
			if digits == 0 {
				first = r
			}
			digits++
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
		default:
			return false
		}
	}
	if !plus && first == '0' {
		return digits == 10
	}
	return digits >= 9 && digits <= 15
}

// ValidEmail accepts one plain address with a dotted domain (no display name).
func ValidEmail(e string) bool {
	e = strings.TrimSpace(e)
	a, err := mail.ParseAddress(e)
	if err != nil || a.Address != e || a.Name != "" {
		return false
	}
	at := strings.LastIndex(e, "@")
	return at > 0 && strings.Contains(e[at+1:], ".") && !strings.HasSuffix(e, ".")
}

// CheckContact is the sign-up rule: both an email and a phone number, each valid. nil when fine.
func CheckContact(email, phone *string) *ContactError {
	e, p := "", ""
	if email != nil {
		e = strings.TrimSpace(*email)
	}
	if phone != nil {
		p = strings.TrimSpace(*phone)
	}
	switch {
	case e == "" && p == "":
		return &ContactError{Code: "missing_contact", Message: "Enter your email address and phone number."}
	case e == "":
		return &ContactError{Code: "missing_email", Message: "Enter your email address."}
	case p == "":
		return &ContactError{Code: "missing_phone", Message: "Enter your phone number."}
	case !ValidEmail(e):
		return &ContactError{Code: "invalid_email", Message: "Enter a valid email address, like name@example.com."}
	case !ValidPhone(p):
		return &ContactError{Code: "invalid_phone", Message: "Enter a valid phone number, like 0712 345 678 or +254 712 345 678."}
	}
	return nil
}

// missingContact lists what a lead lacks ("email", "phone"), nil when it has both.
func missingContact(email, phone *string) []any {
	var out []any
	if email == nil || strings.TrimSpace(*email) == "" {
		out = append(out, "email")
	}
	if phone == nil || strings.TrimSpace(*phone) == "" {
		out = append(out, "phone")
	}
	return out
}

// trimContact trims the email and phone in place (a sign-up's stray spaces never reach the row).
func trimContact(in *CreateInput) {
	for _, p := range []**string{&in.Email, &in.Phone} {
		if *p == nil {
			continue
		}
		v := strings.TrimSpace(**p)
		if v == "" {
			*p = nil
			continue
		}
		*p = &v
	}
}
