// Package gbp reads a tenant's Google Business Profile through ordering-backend, which owns the
// connection and its tokens (growth plan Phase 6; contract in ordering-backend docs/integrations.md
// "Business Profile for other services", ordering 2e50d91). MarketFlow never holds the Google
// token: it asks ordering under the shared internal service key.
package gbp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls ordering-backend's S2S Business Profile routes.
type Client struct {
	Base string // ordering-backend, e.g. http://ordering-backend.ordering.svc.cluster.local:4000
	Key  string // INTERNAL_SERVICE_KEY, sent as X-API-Key
	HTTP *http.Client
}

// Status is the tenant's connection as ordering sees it.
type Status struct {
	Configured   bool   `json:"configured"`
	Connected    bool   `json:"connected"`
	Status       string `json:"status"`
	PlaceID      string `json:"place_id"`
	LocationID   string `json:"location_id"`
	LocationName string `json:"location_name"`
	ReviewURL    string `json:"review_url"`
}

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

// Error is ordering's {code, error} answer. Code gbp_not_approved means Google has not granted the
// project Business Profile API access yet: show it, never retry it. Ordering already retries 429
// and 5xx from Google three times, so MarketFlow retries only when ordering itself could not be
// reached or answered without a code of its own (retry.go).
type Error struct {
	HTTPStatus int
	Code       string `json:"code"`
	Message    string `json:"error"`
	Status     string `json:"status"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("ordering google %d %s: %s", e.HTTPStatus, e.Code, e.Message)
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

// Status reads the tenant's connection.
func (c Client) Status(ctx context.Context, tenant string) (Status, error) {
	var out Status
	err := c.do(ctx, http.MethodGet, "/api/v1/s2s/"+url.PathEscape(tenant)+"/google/status", nil, &out)
	return out, err
}

// Reviews reads one page of reviews changed after since (zero reads all), newest change first.
func (c Client) Reviews(ctx context.Context, tenant string, since time.Time, pageToken string) (ReviewPage, error) {
	q := url.Values{}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	if pageToken != "" {
		q.Set("page_token", pageToken)
	}
	path := "/api/v1/s2s/" + url.PathEscape(tenant) + "/google/reviews"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out ReviewPage
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// ReplyTo posts or replaces the business's reply on a review.
func (c Client) ReplyTo(ctx context.Context, tenant, reviewID, comment string) error {
	return c.do(ctx, http.MethodPut, "/api/v1/s2s/"+url.PathEscape(tenant)+"/google/reviews/"+url.PathEscape(reviewID)+"/reply",
		map[string]string{"comment": comment}, nil)
}

// once makes one call; do (retry.go) wraps it with bounded retries.
func (c Client) once(ctx context.Context, method, path string, body []byte, out any) error {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 45 * time.Second} // ordering may retry Google three times inside
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.Base, "/")+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.Key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		e := &Error{HTTPStatus: resp.StatusCode}
		if json.Unmarshal(data, e) != nil || e.Code == "" {
			e.Code, e.Message = "http_error", strings.TrimSpace(string(data[:min(len(data), 200)]))
		}
		return e
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}
