package gbp

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"
)

// Attempts bounds the tries of one call. Ordering already retries Google three times, so
// MarketFlow only retries ordering itself: a network error, a 429, or a 502 to 504 that carries no
// ordering code (an ingress or a restarting pod). A coded answer (gbp_not_approved, not_connected,
// google_error after ordering's own tries) is final.
const Attempts = 3

// retryBase is the first wait; each later wait doubles, plus up to a quarter of jitter.
var retryBase = 500 * time.Millisecond

// retryable says whether another try may help.
func retryable(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return true // ordering not reached
	}
	if e.Code != "http_error" {
		return false
	}
	return e.HTTPStatus == http.StatusTooManyRequests || (e.HTTPStatus >= 502 && e.HTTPStatus <= 504)
}

// idempotent methods may be sent again. A POST (a new post, a photo) is sent once: a lost answer
// could otherwise publish twice, and the publishing runner has its own backoff for it.
func idempotent(method string) bool { return method != http.MethodPost }

func (c Client) do(ctx context.Context, method, path string, body, out any) error {
	var raw []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		raw = b
	}
	tries := 1
	if idempotent(method) {
		tries = Attempts
	}
	wait := retryBase
	var err error
	for i := 1; ; i++ {
		err = c.once(ctx, method, path, raw, out)
		if err == nil || i >= tries || !retryable(err) || ctx.Err() != nil {
			return err
		}
		d := wait + time.Duration(rand.Int64N(int64(wait/4)+1))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(d):
		}
		wait *= 2
	}
}
