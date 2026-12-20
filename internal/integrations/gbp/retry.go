package gbp

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"
)

// Attempts bounds the tries of one Google call. A busy answer (429 that is not the approval case),
// a 5xx or no answer at all is tried again; anything else is final.
const Attempts = 3

// retryBase is the first wait; each later wait doubles, plus up to a quarter of jitter, capped.
var (
	retryBase = 400 * time.Millisecond
	retryCap  = 4 * time.Second
)

// retryable says whether another try may help.
func retryable(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return !isNotApproved(err) && (ae.StatusCode == http.StatusTooManyRequests || ae.StatusCode >= 500)
	}
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// idempotent methods may be sent again. A POST (a new post, a photo) is sent once: a lost answer
// could otherwise publish twice, and the publishing runner has its own backoff for it.
func idempotent(method string) bool { return method != http.MethodPost }

func (a API) do(ctx context.Context, token, method, u string, body, out any) error {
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
		err = a.once(ctx, token, method, u, raw, out)
		if err == nil || i >= tries || !retryable(err) || ctx.Err() != nil {
			return err
		}
		d := wait + time.Duration(rand.Int64N(int64(wait/4)+1))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(d):
		}
		wait = min(wait*2, retryCap)
	}
}
