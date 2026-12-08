// Package indexnow tells Bing, Yandex, Seznam, Naver and the other IndexNow engines that pages
// changed (growth plan Phase 6; protocol at www.indexnow.org/documentation, read 2026-12-08). One
// POST carries up to 10,000 URLs of one host with the key; the engines fetch https://{host}/{key}.txt
// to check that the host owns the key. Google does not take IndexNow; Search Console covers it.
package indexnow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Endpoint is the shared IndexNow endpoint; every participating engine receives what it is sent.
const Endpoint = "https://api.indexnow.org/indexnow"

// MaxURLs is the most URLs one submission may carry.
const MaxURLs = 10000

// Attempts bounds the tries of one submission; the first wait is retryBase, doubling with up to a
// quarter of jitter.
const Attempts = 3

var retryBase = 2 * time.Second

// Client submits URLs.
type Client struct {
	Endpoint string // "" is Endpoint
	Key      string
	HTTP     *http.Client
}

// Error is an answer IndexNow refused. 400 bad request, 403 key not valid, 422 URLs not of the
// host are final; 429 and 5xx are tried again.
type Error struct{ Status int }

func (e *Error) Error() string { return fmt.Sprintf("indexnow answered %d", e.Status) }

func retryable(err error) bool {
	e, ok := err.(*Error)
	return !ok || e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// Submit sends the URLs of one host (https://host). urls beyond MaxURLs are left out.
func (c Client) Submit(ctx context.Context, base string, urls []string) error {
	if c.Key == "" || len(urls) == 0 {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("indexnow: bad host %q", base)
	}
	if len(urls) > MaxURLs {
		urls = urls[:MaxURLs]
	}
	body, _ := json.Marshal(map[string]any{"host": u.Host, "key": c.Key,
		"keyLocation": strings.TrimSuffix(base, "/") + "/" + c.Key + ".txt", "urlList": urls})
	wait := retryBase
	for i := 1; ; i++ {
		err = c.once(ctx, body)
		if err == nil || i >= Attempts || !retryable(err) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait + time.Duration(rand.Int64N(int64(wait/4)+1))):
		}
		wait *= 2
	}
}

func (c Client) once(ctx context.Context, body []byte) error {
	ep := c.Endpoint
	if ep == "" {
		ep = Endpoint
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, ep, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 35 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted {
		return nil
	}
	return &Error{Status: resp.StatusCode}
}

// ValidKey says a key is what IndexNow accepts: 8 to 128 characters of a-z, A-Z, 0-9 and "-".
func ValidKey(k string) bool {
	if len(k) < 8 || len(k) > 128 {
		return false
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}
