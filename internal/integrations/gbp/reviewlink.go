package gbp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// The tenant's "Review us on Google" link has one home: auth-api tenant metadata
// google_review_url (owner 2026-12-07), read through the shared tenant cache by Vera, Hadia,
// ordering's order pages and order emails. When a business picks its location here, MarketFlow
// sets that link; auth-api keeps a link a person pasted instead.

const writeReviewBase = "https://search.google.com/local/writereview"

// placeIDPattern matches a Google Place ID (20 to 250 letters, digits, _ and -).
var placeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{20,250}$`)

// googleReviewHosts are the hosts a review link may point at: Google Search and Maps and the
// short links a Business Profile hands out. Same list as auth-api.
var googleReviewHosts = map[string]bool{
	"search.google.com": true, "www.google.com": true, "google.com": true, "maps.google.com": true,
	"g.page": true, "maps.app.goo.gl": true, "goo.gl": true, "g.co": true,
}

// WriteReviewURL is Google's write-a-review link for a Place ID.
func WriteReviewURL(placeID string) string {
	return writeReviewBase + "?placeid=" + url.QueryEscape(placeID)
}

// NormalizeReviewLink accepts a Place ID or an https link on a Google host and returns the link
// customers open, "" when the value is neither.
func NormalizeReviewLink(input string) string {
	in := strings.TrimSpace(input)
	if in == "" {
		return ""
	}
	if !strings.ContainsAny(in, "/.") {
		if placeIDPattern.MatchString(in) {
			return WriteReviewURL(in)
		}
		return ""
	}
	if !strings.Contains(in, "://") {
		in = "https://" + in
	}
	u, err := url.Parse(in)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !googleReviewHosts[host] && !strings.HasSuffix(host, ".google.com") {
		return ""
	}
	if u.Scheme == "http" {
		u.Scheme = "https"
	}
	if u.Scheme != "https" {
		return ""
	}
	for _, k := range []string{"placeid", "place_id"} {
		if v := strings.TrimSpace(u.Query().Get(k)); placeIDPattern.MatchString(v) {
			return WriteReviewURL(v)
		}
	}
	return u.String()
}

// ReviewURLFor is the link for a location: from its Place ID, else Google's own new-review link.
func ReviewURLFor(placeID, newReviewURI string) string {
	if placeIDPattern.MatchString(strings.TrimSpace(placeID)) {
		return WriteReviewURL(strings.TrimSpace(placeID))
	}
	return NormalizeReviewLink(newReviewURI)
}

// SSOLink sets the tenant's review link in auth-api (PUT /api/v1/s2s/{slug}/google-review).
type SSOLink struct {
	AuthURL string
	Key     string
	HTTP    *http.Client
}

// Push sends the link. Three tries on a network error or 5xx with backoff and jitter; a 4xx is
// final. The returned error is for the caller's log: a connection never fails over it.
func (l SSOLink) Push(ctx context.Context, slug, reviewURL string) error {
	if strings.TrimSpace(l.AuthURL) == "" || l.Key == "" || slug == "" || reviewURL == "" {
		return nil
	}
	body, _ := json.Marshal(map[string]string{"url": reviewURL})
	endpoint := strings.TrimSuffix(l.AuthURL, "/") + "/api/v1/s2s/" + url.PathEscape(slug) + "/google-review"
	hc := l.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	wait := 300 * time.Millisecond
	var last error
	for attempt := 1; attempt <= 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", l.Key)
		resp, err := hc.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			switch {
			case resp.StatusCode < 300:
				return nil
			case resp.StatusCode < 500:
				return fmt.Errorf("auth-api refused the review link: HTTP %d", resp.StatusCode)
			}
			err = fmt.Errorf("auth-api HTTP %d", resp.StatusCode)
		}
		last = err
		if attempt < 3 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait + time.Duration(rand.Int64N(int64(wait/2)+1))):
			}
			wait = min(wait*2, 2*time.Second)
		}
	}
	return fmt.Errorf("review link not sent to auth-api after 3 tries: %w", last)
}
