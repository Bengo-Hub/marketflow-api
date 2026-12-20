// Package gbp is MarketFlow's Google Business Profile connection (owner 2026-12-20: MarketFlow
// owns it; ordering held it until then). The tenant's connection is its google_business_location
// ConnectedAccount row (store.go): tokens as ciphertext, the chosen location in metadata. Client
// runs every Business Profile call the Search page, the review sync, the presence work and
// Business Profile posts make, with one retry rule (retry.go) and one error contract (Error).
package gbp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Connection is a tenant's Business Profile connection.
type Connection struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	Account      string // accounts/{id}
	Location     string // accounts/{a}/locations/{l}; "" while the business still picks one
	LocationName string
	PlaceID      string
	ReviewURL    string
	Expired      bool // Google refused the refresh token: only a new connect helps
}

// Connections finds a tenant's connection and hands out working access tokens.
type Connections interface {
	// Configured says the platform Google client for Business Profiles is saved.
	Configured(ctx context.Context) bool
	// Find returns the tenant's connection, nil when it has none.
	Find(ctx context.Context, tenantID uuid.UUID) (*Connection, error)
	// AccessToken returns a valid access token; ErrReconnect when Google refused the grant.
	AccessToken(ctx context.Context, c *Connection) (string, error)
}

// ErrReconnect means Google refused the stored refresh token.
var ErrReconnect = errors.New("google access expired, connect again")

// Client is the Business Profile for one service process. A nil Conns answers not_configured.
type Client struct {
	API
	Conns Connections
}

// Status is the tenant's connection.
type Status struct {
	Configured   bool   `json:"configured"`
	Connected    bool   `json:"connected"`
	Status       string `json:"status"` // disconnected, needs_location, connected, reconnect
	PlaceID      string `json:"place_id"`
	LocationID   string `json:"location_id"`
	LocationName string `json:"location_name"`
	ReviewURL    string `json:"review_url"`
}

// Connection states.
const (
	StateDisconnected  = "disconnected"
	StateNeedsLocation = "needs_location"
	StateConnected     = "connected"
	StateReconnect     = "reconnect"
)

// Reply is the business's answer on a review.
type Reply struct {
	Comment    string    `json:"comment"`
	UpdateTime time.Time `json:"update_time"`
}

// Review is one Google review.
type Review struct {
	ID         string    `json:"id"`
	Stars      int       `json:"stars"`
	Text       string    `json:"text"`
	AuthorName string    `json:"author_name"`
	CreateTime time.Time `json:"create_time"`
	UpdateTime time.Time `json:"update_time"`
	Reply      *Reply    `json:"reply"`
}

// ReviewPage is one page of reviews, newest change first.
type ReviewPage struct {
	Reviews       []Review `json:"reviews"`
	NextPageToken string   `json:"next_page_token"`
	Total         int      `json:"total"`
	AverageRating float64  `json:"average_rating"`
}

// Error is a refusal with a code the callers act on. gbp_not_approved means Google has not
// granted the project Business Profile API access: show it, never retry it. not_connected,
// no_location and reconnect ask the business to connect or pick a location. google_error is
// Google failing after this package's own bounded tries.
type Error struct {
	HTTPStatus int
	Code       string `json:"code"`
	Message    string `json:"error"`
	Status     string `json:"status"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("business profile %d %s: %s", e.HTTPStatus, e.Code, e.Message)
}

// NotApproved says the platform's Google project has no Business Profile API access yet.
func NotApproved(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == "gbp_not_approved"
}

// NotConnected says the tenant has no usable connection (none, no location picked, or reconnect).
func NotConnected(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Code == "not_connected" || e.Code == "no_location" || e.Code == "reconnect")
}

func invalid(format string, a ...any) error {
	return &Error{HTTPStatus: http.StatusBadRequest, Code: "invalid_request", Message: fmt.Sprintf(format, a...)}
}

var (
	errNotConfigured = &Error{HTTPStatus: http.StatusServiceUnavailable, Code: "not_configured", Message: "the Google Business Profile client is not set up"}
	errNotConnected  = &Error{HTTPStatus: http.StatusConflict, Code: "not_connected", Message: "the business has not connected its Google Business Profile", Status: StateDisconnected}
	errNoLocation    = &Error{HTTPStatus: http.StatusConflict, Code: "no_location", Message: "the business has not chosen its location", Status: StateNeedsLocation}
	errReconnect     = &Error{HTTPStatus: http.StatusConflict, Code: "reconnect", Message: "Google access expired; the business must connect again", Status: StateReconnect}
)

// MapError maps a Google, token or network failure to the contract (an *Error).
func MapError(err error) error { return googleErr(err) }

// googleErr maps a Google or network failure to the contract.
func googleErr(err error) error {
	var e *Error
	if err == nil || errors.As(err, &e) {
		return err
	}
	if errors.Is(err, ErrReconnect) {
		return errReconnect
	}
	if isNotApproved(err) {
		return &Error{HTTPStatus: http.StatusServiceUnavailable, Code: "gbp_not_approved", Message: "Google has not approved Business Profile access for this project yet"}
	}
	return &Error{HTTPStatus: http.StatusBadGateway, Code: "google_error", Message: err.Error()}
}

func parseTenant(tenant string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(tenant))
	if err != nil {
		return uuid.Nil, invalid("tenant must be a tenant id")
	}
	return id, nil
}

// StateOf is the connection's state.
func StateOf(c *Connection) string {
	switch {
	case c == nil:
		return StateDisconnected
	case c.Expired:
		return StateReconnect
	case c.Location == "":
		return StateNeedsLocation
	}
	return StateConnected
}

// Status reads the tenant's connection. It makes no Google call.
func (c Client) Status(ctx context.Context, tenant string) (Status, error) {
	if c.Conns == nil {
		return Status{Status: StateDisconnected}, errNotConfigured
	}
	tid, err := parseTenant(tenant)
	if err != nil {
		return Status{}, err
	}
	out := Status{Configured: c.Conns.Configured(ctx), Status: StateDisconnected}
	conn, err := c.Conns.Find(ctx, tid)
	if err != nil || conn == nil {
		return out, err
	}
	out.Status = StateOf(conn)
	out.Connected = out.Status == StateConnected
	out.PlaceID, out.LocationID, out.LocationName, out.ReviewURL = conn.PlaceID, conn.Location, conn.LocationName, conn.ReviewURL
	return out, nil
}

// location returns a token and the chosen location, or the connection errors.
func (c Client) location(ctx context.Context, tenant string) (string, string, error) {
	if c.Conns == nil {
		return "", "", errNotConfigured
	}
	tid, err := parseTenant(tenant)
	if err != nil {
		return "", "", err
	}
	conn, err := c.Conns.Find(ctx, tid)
	if err != nil {
		return "", "", err
	}
	switch StateOf(conn) {
	case StateDisconnected:
		return "", "", errNotConnected
	case StateReconnect:
		return "", "", errReconnect
	case StateNeedsLocation:
		return "", "", errNoLocation
	}
	tok, err := c.Conns.AccessToken(ctx, conn)
	if err != nil {
		return "", "", googleErr(err)
	}
	return tok, strings.Trim(conn.Location, "/"), nil
}

var starWords = map[string]int{"ONE": 1, "TWO": 2, "THREE": 3, "FOUR": 4, "FIVE": 5}

func parseTime(v string) time.Time {
	t, _ := time.Parse(time.RFC3339, v)
	return t
}

func toReview(rv googleReview) Review {
	out := Review{ID: rv.ReviewID, Stars: starWords[rv.StarRating], Text: rv.Comment, AuthorName: rv.Reviewer.DisplayName,
		CreateTime: parseTime(rv.CreateTime), UpdateTime: parseTime(rv.UpdateTime)}
	if rv.ReviewReply != nil {
		out.Reply = &Reply{Comment: rv.ReviewReply.Comment, UpdateTime: parseTime(rv.ReviewReply.UpdateTime)}
	}
	return out
}

// Reviews reads one page of reviews changed after since (zero reads all), newest change first.
// Google lists by update time, so the page stops (no next token) once since is passed.
func (c Client) Reviews(ctx context.Context, tenant string, since time.Time, pageToken string) (ReviewPage, error) {
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return ReviewPage{}, err
	}
	page, err := c.listReviews(ctx, tok, loc, pageToken)
	if err != nil {
		return ReviewPage{}, googleErr(err)
	}
	out := ReviewPage{Reviews: []Review{}, NextPageToken: page.NextPageToken, Total: page.TotalReviewCount, AverageRating: page.AverageRating}
	for _, rv := range page.Reviews {
		r := toReview(rv)
		if !since.IsZero() && !r.UpdateTime.IsZero() && r.UpdateTime.Before(since) {
			out.NextPageToken = ""
			break
		}
		out.Reviews = append(out.Reviews, r)
	}
	return out, nil
}

// maxReplyLength is Google's reply limit.
const maxReplyLength = 4096

// ReplyTo posts or replaces the business's reply on a review of the chosen location.
func (c Client) ReplyTo(ctx context.Context, tenant, reviewID, comment string) error {
	comment = strings.TrimSpace(comment)
	if comment == "" || len(comment) > maxReplyLength {
		return invalid("a reply has 1 to %d characters", maxReplyLength)
	}
	tok, loc, err := c.location(ctx, tenant)
	if err != nil {
		return err
	}
	name, err := reviewResourceName(loc, reviewID)
	if err != nil {
		return err
	}
	return googleErr(c.replyToReview(ctx, tok, name, comment))
}

// GetReview reads one review with a token the caller holds (the new-review push).
func (a API) GetReview(ctx context.Context, token, name string) (Review, error) {
	rv, err := a.getReview(ctx, token, name)
	if err != nil {
		return Review{}, googleErr(err)
	}
	return toReview(rv), nil
}

// reviewResourceName builds the review's full name under the chosen location and refuses a name
// that points at another location.
func reviewResourceName(location, reviewID string) (string, error) {
	id := strings.Trim(reviewID, "/")
	if id == "" {
		return "", invalid("that review is not on the chosen location")
	}
	if !strings.Contains(id, "/") {
		return location + "/reviews/" + id, nil
	}
	prefix := location + "/reviews/"
	if !strings.HasPrefix(id, prefix) || strings.Contains(strings.TrimPrefix(id, prefix), "/") {
		return "", invalid("that review is not on the chosen location")
	}
	return id, nil
}

// JoinLocation combines an account with a (possibly relative) location name into the
// accounts/{a}/locations/{l} form the v4 API expects.
func JoinLocation(account, location string) string {
	location = strings.Trim(location, "/")
	if location == "" || strings.HasPrefix(location, "accounts/") {
		return location
	}
	account = strings.Trim(account, "/")
	if account == "" || !strings.HasPrefix(location, "locations/") {
		return location
	}
	return account + "/" + location
}

// AccountOf returns accounts/{id} from accounts/{id}/locations/{id}.
func AccountOf(location string) string {
	parts := strings.Split(strings.Trim(location, "/"), "/")
	if len(parts) >= 2 && parts[0] == "accounts" && parts[1] != "" {
		return parts[0] + "/" + parts[1]
	}
	return ""
}
