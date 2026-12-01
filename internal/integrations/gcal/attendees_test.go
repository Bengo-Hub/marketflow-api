package gcal

import (
	"fmt"
	"testing"
)

// The visitor comes first, the team after, each address once, never the calendar's own address,
// and at most maxTeamGuests team members.
func TestEventAttendees(t *testing.T) {
	team := []string{"Owner@Biz.com", "visitor@x.com", "", "admin@biz.com", "owner@biz.com"}
	for i := range 20 {
		team = append(team, fmt.Sprintf("m%d@biz.com", i))
	}
	got := eventAttendees(EventInput{AttendeeEmail: "Visitor@x.com", AttendeeName: "V", TeamEmails: team}, "admin@biz.com")
	if got[0].Email != "Visitor@x.com" || got[0].DisplayName != "V" {
		t.Fatalf("first = %+v, want the visitor", got[0])
	}
	if got[1].Email != "owner@biz.com" {
		t.Fatalf("second = %q, want owner@biz.com", got[1].Email)
	}
	if len(got) != 1+maxTeamGuests {
		t.Fatalf("attendees = %d, want %d", len(got), 1+maxTeamGuests)
	}
	seen := map[string]bool{}
	for _, a := range got {
		if a.Email == "admin@biz.com" || seen[a.Email] {
			t.Fatalf("unexpected or repeated %q", a.Email)
		}
		seen[a.Email] = true
	}
	if none := eventAttendees(EventInput{}, "primary"); len(none) != 0 {
		t.Fatalf("no one to invite: got %d", len(none))
	}
}
