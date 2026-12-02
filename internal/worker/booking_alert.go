package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
)

// A call a visitor books reaches the team by email with the time, the join link and an add to
// calendar link (owner report 2026-12-01: a booking from a Google ad reached nobody, because the
// only email was the generic new lead alert, and the calendar event sat on the connected calendar
// with no one from the team invited). The sweep runs on the lead response tick for every tenant, so
// it covers each way a meeting is booked (booking page, assistant, a known person booking again,
// which makes no lead.created) without a hook inside the meetings module.

const (
	bookingAlertKey      = "team_alert_sent_at"  // set on the meeting once the team was told
	bookingAlertTries    = "team_alert_attempts" // failed sends so far
	bookingAlertNext     = "team_alert_next_at"  // earliest next try after a failed send
	bookingAlertMaxTries = 6
	bookingAlertSettle   = 20 * time.Second // lets the calendar push add the Meet link first
	bookingAlertLookback = 24 * time.Hour
	bookingAlertBase     = 2 * time.Minute
	bookingAlertCap      = 2 * time.Hour
)

// visitorBooked reports whether a visitor booked the meeting (the booking page or the assistant),
// not the team adding one for itself.
func visitorBooked(m *ent.ScheduledMeeting, leadSource string) bool {
	if _, ok := m.Metadata["booking_reason"]; ok {
		return true
	}
	if s, _ := m.Metadata["source"].(string); s == "assistant" {
		return true
	}
	return bookingSource(leadSource)
}

// FlushBookings emails the team about the tenant's calls booked by visitors that no alert named
// yet. A failed send is tried again with exponential backoff and jitter, at most
// bookingAlertMaxTries times. It returns how many meetings were announced.
func (h *NewLeadAlertHandler) FlushBookings(ctx context.Context, t *ent.Tenant) (int, error) {
	if h == nil || h.db == nil || h.notif == nil {
		return 0, nil
	}
	now := h.nowFn().UTC()
	// A known customer's booking has a contact and no lead (owner, 2026-12-02), so it counts too.
	rows, err := h.db.ScheduledMeeting.Query().Where(scheduledmeeting.TenantID(t.ID),
		scheduledmeeting.Or(scheduledmeeting.LeadIDNotNil(), scheduledmeeting.ContactIDNotNil()),
		scheduledmeeting.StatusEQ("scheduled"), scheduledmeeting.CreatedAtGTE(now.Add(-bookingAlertLookback)),
		scheduledmeeting.CreatedAtLTE(now.Add(-bookingAlertSettle)), metaKeyAbsent(scheduledmeeting.FieldMetadata, bookingAlertKey)).
		WithLead().WithContact().Order(ent.Asc(scheduledmeeting.FieldCreatedAt)).Limit(maxLeadsPerAlert).All(ctx)
	if err != nil {
		return 0, err
	}
	var emails []string
	sent := 0
	for _, m := range rows {
		l, link := m.Edges.Lead, ""
		if l != nil {
			link = h.leadLink(t, l.ID)
		} else if c := m.Edges.Contact; c != nil {
			// Only a visitor's booking (it has a reason, or the assistant made it): the team adding
			// a call with a contact for itself needs no email.
			l, link = contactAsLead(c, m), h.contactLink(t, c.ID)
		}
		if l == nil || !visitorBooked(m, l.Source) || !bookingAlertDue(m, now) {
			continue
		}
		if emails == nil {
			if emails, err = rbac.TenantAdminEmails(ctx, h.db, t.ID, rbac.NoticeRoles); err != nil || len(emails) == 0 {
				return sent, err
			}
		}
		subject, body := bookingAlertText(m, l, t, link)
		ok := 0
		for _, email := range emails {
			if err := h.notif.Send(ctx, t.ID.String(), notifications.Message{
				Channel: "email", Recipient: email, Subject: subject, Body: body,
				Metadata:       map[string]string{"source": "marketflow", "kind": "booking_alert"},
				IdempotencyKey: "booking-alert-" + m.ID.String() + "-" + email,
			}); err != nil {
				h.logger.Warn("booking alert not sent", zap.String("meeting", m.ID.String()), zap.Error(err))
				continue
			}
			ok++
		}
		patch := map[string]any{}
		if ok > 0 {
			patch[bookingAlertKey] = now.Format(time.RFC3339)
			sent++
		} else {
			tries := 1
			if n, isNum := m.Metadata[bookingAlertTries].(float64); isNum {
				tries = int(n) + 1
			}
			patch[bookingAlertTries] = tries
			if tries >= bookingAlertMaxTries {
				// Given up: marked so the sweep stops; the lead's own alert and reminders still run.
				patch[bookingAlertKey] = "gave_up"
				h.logger.Error("booking alert given up", zap.String("meeting", m.ID.String()), zap.Int("tries", tries))
			} else {
				patch[bookingAlertNext] = now.Add(bookingAlertBackoff(tries)).Format(time.RFC3339)
			}
		}
		if err := patchMeetingMeta(ctx, h.db, m.ID, patch); err != nil {
			h.logger.Warn("booking alert state", zap.String("meeting", m.ID.String()), zap.Error(err))
		}
	}
	return sent, nil
}

// bookingAlertDue reports whether a meeting whose last send failed may be tried again.
func bookingAlertDue(m *ent.ScheduledMeeting, now time.Time) bool {
	next, _ := m.Metadata[bookingAlertNext].(string)
	if next == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, next)
	return err != nil || !now.Before(t)
}

// bookingAlertBackoff is the wait after the n-th failed send: bookingAlertBase doubling to
// bookingAlertCap, plus up to 20% jitter.
func bookingAlertBackoff(n int) time.Duration {
	d := bookingAlertBase
	for i := 1; i < n && d < bookingAlertCap; i++ {
		d *= 2
	}
	if d > bookingAlertCap {
		d = bookingAlertCap
	}
	return d + time.Duration(rand.Int64N(int64(d/5)+1))
}

// bookingAlertText is the email: who booked, about what, when in the business's time zone, how to
// join, an add to calendar link for each team member, and how to reach the person.
func bookingAlertText(m *ent.ScheduledMeeting, l *ent.Lead, t *ent.Tenant, leadLink string) (string, string) {
	loc := leadresponse.TenantLocation(t)
	at := m.ScheduledAt.In(loc)
	minutes := 30
	if m.DurationMinutes > 0 {
		minutes = m.DurationMinutes
	}
	name := strings.TrimSpace(deref(m.AttendeeName))
	if name == "" {
		name = leadDisplayName(l)
	}
	when := at.Format("Mon 2 Jan 2006, 15:04") + " (" + loc.String() + ")"
	subject := "Call booked: " + name + ", " + at.Format("Mon 2 Jan, 15:04")
	reason := meetingReason(m)
	lines := []string{name + " booked a call with you.", ""}
	existing := existingCustomer(m)
	if existing {
		subject = "Existing customer call booked: " + name + ", " + at.Format("Mon 2 Jan, 15:04")
		who := "Existing customer"
		if s, _ := m.Metadata["linked_tenant_slug"].(string); s != "" {
			who += " (business " + s + ")"
		}
		lines = []string{name + " booked a call with you.", who + ".", ""}
	}
	if reason != "" {
		lines = append(lines, "About: "+reason)
	}
	lines = append(lines, "When: "+when, fmt.Sprintf("Length: %d minutes", minutes))
	join := strings.TrimSpace(deref(m.MeetingURL))
	if join != "" {
		lines = append(lines, "Join: "+join)
	}
	lines = append(lines, "Add it to your calendar: "+addToCalendarLink(m, name, reason, join, minutes))
	if link := strings.TrimSpace(deref(m.GoogleEventLink)); link != "" {
		lines = append(lines, "Event on the connected calendar: "+link)
	}
	it := alertItem(l, t, leadLink)
	contact := []string{}
	if it.Phone != "" {
		contact = append(contact, "Phone: "+it.Phone)
	}
	if it.WhatsApp != "" {
		contact = append(contact, "WhatsApp: "+it.WhatsApp)
	}
	if e := strings.TrimSpace(deref(m.AttendeeEmail)); e != "" {
		contact = append(contact, "Email: "+e)
	} else if it.Email != "" {
		contact = append(contact, "Email: "+it.Email)
	}
	if it.Message != "" {
		contact = append(contact, "Their note: "+it.Message)
	}
	if existing && m.LeadID == nil {
		contact = append(contact, "Open the contact: "+leadLink)
	} else {
		contact = append(contact, "Came in from: "+it.Source+adNote(l), "Open the lead: "+leadLink)
	}
	body := strings.Join(lines, "\n") + "\n\n" + strings.Join(contact, "\n")
	return subject, body
}

// existingCustomer reports whether a known customer booked the meeting.
func existingCustomer(m *ent.ScheduledMeeting) bool {
	v, _ := m.Metadata["existing_customer"].(bool)
	return v
}

// contactAsLead stands a contact in for the lead the alert text reads from, for a known customer's
// booking that made no lead.
func contactAsLead(c *ent.Contact, m *ent.ScheduledMeeting) *ent.Lead {
	src := ""
	if existingCustomer(m) {
		src = "booking"
	}
	return &ent.Lead{ID: c.ID, TenantID: c.TenantID, FirstName: c.FirstName, LastName: c.LastName,
		Email: c.Email, Phone: c.Phone, Source: src, Metadata: map[string]any{}}
}

// contactLink is the contact's page in the app.
func (h *NewLeadAlertHandler) contactLink(t *ent.Tenant, id uuid.UUID) string {
	if t.Slug != "" {
		return h.appURL + "/" + t.Slug + "/contacts/" + id.String()
	}
	return h.appURL + "/contacts/" + id.String()
}

// meetingReason is the booking reason's label, else the meeting type in words.
func meetingReason(m *ent.ScheduledMeeting) string {
	if r, ok := m.Metadata["booking_reason"].(map[string]any); ok {
		if s, _ := r["label"].(string); s != "" {
			return s
		}
	}
	if m.MeetingType != "" {
		return strings.ReplaceAll(m.MeetingType, "_", " ")
	}
	return ""
}

// adNote says the person came from an ad click and, once known, which campaign.
func adNote(l *ent.Lead) string {
	if ac, ok := l.Metadata["ad_campaign"].(map[string]any); ok {
		if n, _ := ac["name"].(string); n != "" {
			return " (ad campaign " + n + ")"
		}
	}
	if g, _ := l.Metadata["gclid"].(string); g != "" {
		return " (a Google ad click)"
	}
	return ""
}

// addToCalendarLink opens Google Calendar with the call filled in, so each team member can keep
// it on their own calendar (the event itself lives on the business's connected calendar).
func addToCalendarLink(m *ent.ScheduledMeeting, name, reason, join string, minutes int) string {
	start := m.ScheduledAt.UTC()
	end := start.Add(time.Duration(minutes) * time.Minute)
	title := "Call with " + name
	if reason != "" {
		title += ": " + reason
	}
	q := url.Values{}
	q.Set("action", "TEMPLATE")
	q.Set("text", title)
	q.Set("dates", start.Format("20060102T150405Z")+"/"+end.Format("20060102T150405Z"))
	if join != "" {
		q.Set("location", join)
		q.Set("details", "Join: "+join)
	}
	return "https://calendar.google.com/calendar/render?" + q.Encode()
}

// metaKeyAbsent is a predicate: the JSON metadata column has no top-level key.
func metaKeyAbsent(column, key string) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		// key is a package constant, never caller input.
		s.Where(entsql.Not(entsql.ExprP("jsonb_exists(COALESCE(" + s.C(column) + ", '{}'::jsonb), '" + key + "')")))
	}
}

// patchMeetingMeta merges keys into a meeting's metadata in one statement (other keys kept).
func patchMeetingMeta(ctx context.Context, db *ent.Client, id uuid.UUID, patch map[string]any) error {
	raw, _ := json.Marshal(patch)
	expr := entsql.ExprFunc(func(b *entsql.Builder) {
		b.WriteString("(COALESCE(" + scheduledmeeting.FieldMetadata + ", '{}'::jsonb) || ")
		b.Arg(string(raw))
		b.WriteString("::jsonb)")
	})
	return db.ScheduledMeeting.Update().Where(scheduledmeeting.ID(id)).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(scheduledmeeting.FieldMetadata, expr) }).Exec(ctx)
}

// bookingCoverage is how the new lead alert treats a lead that booked a call.
type bookingCoverage int

const (
	bookingNone    bookingCoverage = iota // no booked call: the lead alert names it
	bookingCovered                        // a visitor booked a call: the booking alert names it
	bookingWait                           // a booking lead whose meeting is not saved yet
)

// bookingWaitFor is how long a booking lead without its meeting waits before the lead alert names
// it anyway (the booking failed after the lead was saved).
const bookingWaitFor = 2 * time.Minute

func (h *NewLeadAlertHandler) bookingCovers(ctx context.Context, l *ent.Lead, now time.Time) bookingCoverage {
	m, err := h.db.ScheduledMeeting.Query().Where(scheduledmeeting.LeadID(l.ID), scheduledmeeting.StatusEQ("scheduled")).
		Order(ent.Desc(scheduledmeeting.FieldCreatedAt)).First(ctx)
	if err == nil && visitorBooked(m, l.Source) {
		return bookingCovered
	}
	if bookingSource(l.Source) && now.Sub(l.CreatedAt) < bookingWaitFor {
		return bookingWait
	}
	return bookingNone
}

// bookingSource reports whether a lead's source is a booking: the booking page, or the assistant's
// book_meeting, which captures the lead just before it books the call.
func bookingSource(source string) bool {
	return source == "booking" || source == "assistant_booking"
}
