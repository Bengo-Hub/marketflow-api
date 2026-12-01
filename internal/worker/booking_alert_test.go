package worker

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func strPtr(s string) *string { return &s }

// The booking email names the person, the time in the business's zone, the join link, an add to
// calendar link and how to reach them.
func TestBookingAlertText(t *testing.T) {
	tz := "Africa/Nairobi"
	tn := &ent.Tenant{Timezone: &tz}
	m := &ent.ScheduledMeeting{ScheduledAt: time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC), DurationMinutes: 45,
		MeetingURL: strPtr("https://meet.google.com/abc"), AttendeeName: strPtr("Martin mulimi"), AttendeeEmail: strPtr("m@example.com"),
		Metadata: map[string]any{"booking_reason": map[string]any{"label": "Point Of Sale(POS) demo"}}}
	l := &ent.Lead{Source: "booking", Phone: strPtr("0712345678"), Metadata: map[string]any{"gclid": "g1"}}
	subject, body := bookingAlertText(m, l, tn, "https://app/leads/1")
	if subject != "Call booked: Martin mulimi, Mon 28 Dec, 16:00" {
		t.Fatalf("subject %q", subject)
	}
	for _, want := range []string{"About: Point Of Sale(POS) demo", "When: Mon 28 Dec 2026, 16:00 (Africa/Nairobi)", "Length: 45 minutes",
		"Join: https://meet.google.com/abc", "calendar.google.com/calendar/render?", "Phone: 0712345678", "WhatsApp: https://wa.me/254712345678",
		"Email: m@example.com", "(a Google ad click)", "Open the lead: https://app/leads/1"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	link := addToCalendarLink(m, "Martin mulimi", "POS demo", "https://meet.google.com/abc", 45)
	u, _ := url.Parse(link)
	if u.Query().Get("dates") != "20261228T130000Z/20261228T134500Z" || u.Query().Get("action") != "TEMPLATE" {
		t.Fatalf("calendar link %s", link)
	}
}

// Only calls visitors booked reach the team; the backoff doubles to its cap with at most a fifth
// of jitter.
func TestVisitorBookedAndBackoff(t *testing.T) {
	if !visitorBooked(&ent.ScheduledMeeting{Metadata: map[string]any{"source": "assistant"}}, "chat") ||
		!visitorBooked(&ent.ScheduledMeeting{}, "assistant_booking") ||
		visitorBooked(&ent.ScheduledMeeting{Metadata: map[string]any{"source": "assistant_team"}}, "manual") {
		t.Fatal("visitorBooked")
	}
	for n, want := range map[int]time.Duration{1: bookingAlertBase, 2: 2 * bookingAlertBase, 20: bookingAlertCap} {
		got := bookingAlertBackoff(n)
		if got < want || got > want+want/5 {
			t.Errorf("try %d: %v, want %v plus up to a fifth", n, got, want)
		}
	}
	now := time.Now()
	if bookingAlertDue(&ent.ScheduledMeeting{Metadata: map[string]any{bookingAlertNext: now.Add(time.Hour).Format(time.RFC3339)}}, now) {
		t.Fatal("not due before next_at")
	}
}
