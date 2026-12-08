package presence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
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

// OrderingGBP calls ordering's routes. A zero URL turns it off.
type OrderingGBP struct {
	URL, Key string
	HTTP     *http.Client
}

// Location reads the location.
func (o *OrderingGBP) Location(ctx context.Context, tid uuid.UUID) (GBPLocation, error) {
	var out GBPLocation
	return out, o.call(ctx, http.MethodGet, tid, nil, &out)
}

// UpdateLocation patches the location and answers it as Google saved it.
func (o *OrderingGBP) UpdateLocation(ctx context.Context, tid uuid.UUID, u GBPUpdate) (GBPLocation, error) {
	var out GBPLocation
	return out, o.call(ctx, http.MethodPatch, tid, u, &out)
}

func (o *OrderingGBP) call(ctx context.Context, method string, tid uuid.UUID, body, out any) error {
	if o == nil || strings.TrimSpace(o.URL) == "" {
		return &OrderingError{Status: http.StatusServiceUnavailable, Code: "not_configured", Msg: "ordering is not configured"}
	}
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(b)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	u := strings.TrimSuffix(o.URL, "/") + "/api/v1/s2s/" + url.PathEscape(tid.String()) + "/google/location"
	req, err := http.NewRequestWithContext(cctx, method, u, payload)
	if err != nil {
		return err
	}
	req.Header.Set(httpware.HeaderAPIKey, o.Key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := o.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 35 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return &OrderingError{Msg: err.Error()}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		return &OrderingError{Status: resp.StatusCode, Code: e.Code, Msg: e.Error}
	}
	return json.Unmarshal(b, out)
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
