package presence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// The Business Profile is reached through ordering, which keeps the token (Phase 6, ordering
// e1edba1): GET and PATCH /api/v1/s2s/{tenant}/google/location under the service key. ordering
// builds Google's updateMask for description, regular_hours, primary_phone and website_uri only,
// and keeps the profile's other phone numbers. Errors are {code, error}; 503 gbp_not_approved
// means the Cloud project has no API access yet and must not be retried.
//
// OrderingGBP is a stand-in for the shared Business Profile client on branch seo-sc-connect
// (internal/integrations/gbp, Location and UpdateLocation on the same routes, with its own
// bounded retries). Once both branches are on main, GBPRemote takes that client through the
// GBPClient interface and OrderingGBP is deleted, so there is one client.

// CodeNotApproved is ordering's answer while Google has not approved Business Profile access.
const CodeNotApproved = "gbp_not_approved"

// OrderingError is an answer ordering refused or failed. Status 0 is a network failure.
type OrderingError struct {
	Status int
	Code   string
	Msg    string
}

func (e *OrderingError) Error() string {
	return fmt.Sprintf("business profile %d %s: %s", e.Status, e.Code, e.Msg)
}

// GBPLocation is the part of ordering's Location answer MarketFlow compares.
type GBPLocation struct {
	Title   string `json:"title"`
	Profile *struct {
		Description string `json:"description"`
	} `json:"profile,omitempty"`
	RegularHours *struct {
		Periods []GooglePeriod `json:"periods"`
	} `json:"regularHours,omitempty"`
	PhoneNumbers *struct {
		PrimaryPhone string `json:"primaryPhone,omitempty"`
	} `json:"phoneNumbers,omitempty"`
	WebsiteURI string `json:"websiteUri,omitempty"`
	Metadata   struct {
		MapsURI string `json:"mapsUri,omitempty"`
	} `json:"metadata"`
}

// GBPUpdate is ordering's whitelisted PATCH body; nil leaves a field as it is.
type GBPUpdate struct {
	Description  *string        `json:"description,omitempty"`
	RegularHours []GooglePeriod `json:"regular_hours,omitempty"`
	PrimaryPhone *string        `json:"primary_phone,omitempty"`
	WebsiteURI   *string        `json:"website_uri,omitempty"`
}

// GBPClient is what the presence work needs from the Business Profile connection.
type GBPClient interface {
	Location(ctx context.Context, tid uuid.UUID) (GBPLocation, error)
	UpdateLocation(ctx context.Context, tid uuid.UUID, u GBPUpdate) (GBPLocation, error)
}

// SharedGBP is the GBPClient over the shared Business Profile client (internal/integrations/gbp),
// the one the Search page, the review sync and Business Profile posts use, so there is one client
// with one retry rule. Its answers are read into the presence types and its errors into
// OrderingError, which the drift check and the retry rule read.
type SharedGBP struct{ C gbp.Client }

func (s SharedGBP) Location(ctx context.Context, tid uuid.UUID) (GBPLocation, error) {
	l, err := s.C.Location(ctx, tid.String())
	if err != nil {
		return GBPLocation{}, orderingErr(err)
	}
	return asGBPLocation(l)
}

func (s SharedGBP) UpdateLocation(ctx context.Context, tid uuid.UUID, u GBPUpdate) (GBPLocation, error) {
	in := gbp.LocationUpdate{Description: u.Description, PrimaryPhone: u.PrimaryPhone, WebsiteURI: u.WebsiteURI}
	if len(u.RegularHours) > 0 {
		b, _ := json.Marshal(u.RegularHours)
		if err := json.Unmarshal(b, &in.RegularHours); err != nil {
			return GBPLocation{}, err
		}
	}
	l, err := s.C.UpdateLocation(ctx, tid.String(), in)
	if err != nil {
		return GBPLocation{}, orderingErr(err)
	}
	return asGBPLocation(l)
}

// asGBPLocation reads the shared client's location into the presence type: both mirror ordering's
// JSON, so the fields carry over by name.
func asGBPLocation(l gbp.Location) (GBPLocation, error) {
	var out GBPLocation
	b, err := json.Marshal(l)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(b, &out)
}

// orderingErr maps the shared client's error to OrderingError; anything else is a failure to reach
// ordering (status 0).
func orderingErr(err error) error {
	var e *gbp.Error
	if errors.As(err, &e) {
		return &OrderingError{Status: e.HTTPStatus, Code: e.Code, Msg: e.Message}
	}
	return &OrderingError{Msg: err.Error()}
}

// GBPRemote is the Business Profile as a Remote.
type GBPRemote struct{ Client GBPClient }

func gbpValues(l GBPLocation) map[string]string {
	out := map[string]string{"website": Normal("website", l.WebsiteURI), "description": "", "phone": "", "hours": ""}
	if l.Profile != nil {
		out["description"] = Normal("description", l.Profile.Description)
	}
	if l.PhoneNumbers != nil {
		out["phone"] = Normal("phone", l.PhoneNumbers.PrimaryPhone)
	}
	if l.RegularHours != nil {
		out["hours"] = GoogleHoursText(l.RegularHours.Periods)
	}
	return out
}

// Read reads the location through ordering.
func (g *GBPRemote) Read(ctx context.Context, tid uuid.UUID, _ Target) (map[string]string, error) {
	l, err := g.Client.Location(ctx, tid)
	if err != nil {
		return nil, err
	}
	return gbpValues(l), nil
}

// Write patches the chosen fields through ordering.
func (g *GBPRemote) Write(ctx context.Context, tid uuid.UUID, _ Target, want Desired, fields []string) error {
	var u GBPUpdate
	for _, k := range fields {
		v, ok := want.Raw[k]
		if !ok {
			continue
		}
		switch k {
		case "description":
			u.Description = &v
		case "phone":
			u.PrimaryPhone = &v
		case "website":
			u.WebsiteURI = &v
		case "hours":
			u.RegularHours = GooglePeriods(want.Hours)
		}
	}
	_, err := g.Client.UpdateLocation(ctx, tid, u)
	return err
}
