// Package gcal integrates Google Calendar for meeting creation.
//
// Credentials model:
//   - Platform-level (shared across all tenants): Google OAuth client ID,
//     client secret, and redirect URL are stored as a ProviderSetting row
//     with tenant_id="platform", provider_type="google_calendar".
//   - Tenant-level: each tenant that links their Google Calendar stores a
//     refresh_token + chosen calendar_id (default "primary") as a ProviderSetting
//     row with tenant_id=<uuid>. No access token is stored — the client
//     refreshes on demand using the refresh_token.
//
// The agentic RAG loop calls marketflow-api's POST /api/v1/meetings with the
// platform API key; that handler builds a ScheduledMeeting and invokes
// gcal.Client.CreateEvent() which pushes the event to the tenant's calendar.
package gcal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
	calendar "google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// PlatformCreds holds the shared OAuth client configuration.
type PlatformCreds struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
}

// TenantCreds holds per-tenant refresh token + chosen calendar.
type TenantCreds struct {
	RefreshToken string
	CalendarID   string // "primary" if empty
}

// EventInput describes a calendar event to create.
type EventInput struct {
	Title         string
	Description   string
	StartsAt      time.Time
	DurationMins  int
	AttendeeEmail string
	AttendeeName  string
	// TeamEmails are the business's own people, invited too so each gets the event on their
	// calendar (owner, 2026-12-01).
	TeamEmails     []string
	OrganizerEmail string
	Location       string
	CreateMeetLink bool // attach a Google Meet conference
}

// EventResult is what the Google API returned.
type EventResult struct {
	EventID    string
	CalendarID string
	HTMLLink   string
	MeetURL    string
}

// Client wraps a per-tenant Calendar service. Construct one per tenant call.
type Client struct {
	platform PlatformCreds
	tenant   TenantCreds
}

// New constructs a Client. CalendarID falls back to "primary".
func New(platform PlatformCreds, tenant TenantCreds) *Client {
	if tenant.CalendarID == "" {
		tenant.CalendarID = "primary"
	}
	return &Client{platform: platform, tenant: tenant}
}

// service builds the tenant-scoped Calendar API client from the configured
// platform OAuth client + tenant refresh token.
func (c *Client) service(ctx context.Context) (*calendar.Service, error) {
	if c.platform.ClientID == "" || c.platform.ClientSecret == "" {
		return nil, fmt.Errorf("gcal: platform OAuth client not configured")
	}
	if c.tenant.RefreshToken == "" {
		return nil, fmt.Errorf("gcal: tenant has not linked a Google Calendar")
	}

	conf := &oauth2.Config{
		ClientID:     c.platform.ClientID,
		ClientSecret: c.platform.ClientSecret,
		RedirectURL:  c.platform.RedirectURL,
		Scopes:       []string{calendar.CalendarEventsScope, calendar.CalendarFreebusyScope},
		Endpoint: oauth2.Endpoint{
			AuthURL:  "https://accounts.google.com/o/oauth2/auth",
			TokenURL: "https://oauth2.googleapis.com/token",
		},
	}
	tok := &oauth2.Token{RefreshToken: c.tenant.RefreshToken}
	httpClient := conf.Client(ctx, tok)

	svc, err := calendar.NewService(ctx, option.WithHTTPClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("gcal service: %w", err)
	}
	return svc, nil
}

// BusyInterval is a single busy block returned by a FreeBusy query.
type BusyInterval struct {
	Start time.Time
	End   time.Time
}

// FreeBusy returns the tenant calendar's busy intervals in [timeMin, timeMax).
func (c *Client) FreeBusy(ctx context.Context, timeMin, timeMax time.Time) ([]BusyInterval, error) {
	svc, err := c.service(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := svc.Freebusy.Query(&calendar.FreeBusyRequest{
		TimeMin: timeMin.Format(time.RFC3339),
		TimeMax: timeMax.Format(time.RFC3339),
		Items:   []*calendar.FreeBusyRequestItem{{Id: c.tenant.CalendarID}},
	}).Do()
	if err != nil {
		return nil, fmt.Errorf("gcal freebusy: %w", err)
	}
	cal, ok := resp.Calendars[c.tenant.CalendarID]
	if !ok {
		return nil, fmt.Errorf("gcal freebusy: no data for calendar %q", c.tenant.CalendarID)
	}
	if len(cal.Errors) > 0 {
		return nil, fmt.Errorf("gcal freebusy: %s", cal.Errors[0].Reason)
	}
	out := make([]BusyInterval, 0, len(cal.Busy))
	for _, b := range cal.Busy {
		start, err := time.Parse(time.RFC3339, b.Start)
		if err != nil {
			continue
		}
		end, err := time.Parse(time.RFC3339, b.End)
		if err != nil {
			continue
		}
		out = append(out, BusyInterval{Start: start, End: end})
	}
	return out, nil
}

// CreateEvent pushes an event to the tenant's Google Calendar.
func (c *Client) CreateEvent(ctx context.Context, in EventInput) (*EventResult, error) {
	svc, err := c.service(ctx)
	if err != nil {
		return nil, err
	}

	end := in.StartsAt.Add(time.Duration(in.DurationMins) * time.Minute)
	ev := &calendar.Event{
		Summary:     in.Title,
		Description: in.Description,
		Location:    in.Location,
		Start:       &calendar.EventDateTime{DateTime: in.StartsAt.Format(time.RFC3339)},
		End:         &calendar.EventDateTime{DateTime: end.Format(time.RFC3339)},
	}
	ev.Attendees = eventAttendees(in, c.tenant.CalendarID)
	call := svc.Events.Insert(c.tenant.CalendarID, ev).SendUpdates("all")
	if in.CreateMeetLink {
		ev.ConferenceData = &calendar.ConferenceData{
			CreateRequest: &calendar.CreateConferenceRequest{
				RequestId:             fmt.Sprintf("mf-%d", in.StartsAt.UnixNano()),
				ConferenceSolutionKey: &calendar.ConferenceSolutionKey{Type: "hangoutsMeet"},
			},
		}
		call = call.ConferenceDataVersion(1)
	}
	created, err := call.Do()
	if err != nil {
		return nil, fmt.Errorf("gcal insert: %w", err)
	}
	out := &EventResult{
		EventID:    created.Id,
		CalendarID: c.tenant.CalendarID,
		HTMLLink:   created.HtmlLink,
	}
	if created.ConferenceData != nil {
		for _, ep := range created.ConferenceData.EntryPoints {
			if ep.EntryPointType == "video" && ep.Uri != "" {
				out.MeetURL = ep.Uri
				break
			}
		}
	}
	return out, nil
}

// ErrNotFound: the event was deleted in Google Calendar (404 or 410).
var ErrNotFound = errors.New("gcal: event not found")

func eventErr(op string, err error) error {
	if err == nil {
		return nil
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && (gerr.Code == http.StatusNotFound || gerr.Code == http.StatusGone) {
		return ErrNotFound
	}
	return fmt.Errorf("gcal %s: %w", op, err)
}

// SetEventStatus sets an event to "cancelled" or "confirmed" and emails the guests. A cancelled
// event stays restorable by confirming it again, which a delete does not allow.
func (c *Client) SetEventStatus(ctx context.Context, calendarID, eventID, status string) error {
	svc, err := c.service(ctx)
	if err != nil {
		return err
	}
	if calendarID == "" {
		calendarID = c.tenant.CalendarID
	}
	_, err = svc.Events.Patch(calendarID, eventID, &calendar.Event{Status: status}).SendUpdates("all").Context(ctx).Do()
	if err != nil {
		return eventErr("patch", err)
	}
	return nil
}

// MoveEvent moves an event to a new start and end and emails the guests the updated invite
// (sendUpdates=all). note, when set, goes at the top of the event description ("Moved: ..."), so
// the guest sees why in the invite.
func (c *Client) MoveEvent(ctx context.Context, calendarID, eventID string, start, end time.Time, note string) error {
	svc, err := c.service(ctx)
	if err != nil {
		return err
	}
	if calendarID == "" {
		calendarID = c.tenant.CalendarID
	}
	patch := &calendar.Event{
		Start: &calendar.EventDateTime{DateTime: start.Format(time.RFC3339)},
		End:   &calendar.EventDateTime{DateTime: end.Format(time.RFC3339)},
	}
	if note != "" {
		cur, gerr := svc.Events.Get(calendarID, eventID).Context(ctx).Do()
		if gerr != nil {
			return eventErr("get", gerr)
		}
		patch.Description = note + "\n\n" + cur.Description
	}
	if _, err := svc.Events.Patch(calendarID, eventID, patch).SendUpdates("all").Context(ctx).Do(); err != nil {
		return eventErr("patch", err)
	}
	return nil
}

// DeleteEvent removes an event; notify emails the guests a cancellation. An event that is
// already gone counts as deleted.
func (c *Client) DeleteEvent(ctx context.Context, calendarID, eventID string, notify bool) error {
	svc, err := c.service(ctx)
	if err != nil {
		return err
	}
	if calendarID == "" {
		calendarID = c.tenant.CalendarID
	}
	updates := "none"
	if notify {
		updates = "all"
	}
	err = eventErr("delete", svc.Events.Delete(calendarID, eventID).SendUpdates(updates).Context(ctx).Do())
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// MarshalResult is a convenience for storing the provider metadata blob.
func (r *EventResult) MarshalResult() json.RawMessage {
	b, _ := json.Marshal(r)
	return b
}

// maxTeamGuests bounds the business's own people added to one event.
const maxTeamGuests = 10

// eventAttendees is the visitor, then the business's team, each address once. The calendar's
// own address is left out (it owns the event already).
func eventAttendees(in EventInput, calendarID string) []*calendar.EventAttendee {
	seen := map[string]bool{strings.ToLower(strings.TrimSpace(calendarID)): true}
	var out []*calendar.EventAttendee
	if e := strings.ToLower(strings.TrimSpace(in.AttendeeEmail)); e != "" {
		seen[e] = true
		out = append(out, &calendar.EventAttendee{Email: in.AttendeeEmail, DisplayName: in.AttendeeName})
	}
	team := 0
	for _, raw := range in.TeamEmails {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" || seen[e] || team >= maxTeamGuests {
			continue
		}
		seen[e] = true
		team++
		out = append(out, &calendar.EventAttendee{Email: e})
	}
	return out
}
