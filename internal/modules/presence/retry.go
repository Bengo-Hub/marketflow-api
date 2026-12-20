package presence

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// Every call to a platform is bounded: each client has its own timeout (Meta 20 s, the YouTube and
// Business Profile clients below), and a busy or failing platform is tried retryAttempts times with
// 1 s and 2 s waits plus up to a quarter of jitter. A refusal (permission, quota, bad value) is
// final, and so is every coded Business Profile answer, its 502 google_error included (the gbp
// client already tried Google three times).
const retryAttempts = 3

// sleeper waits between tries; tests replace it.
type sleeper func(ctx context.Context, d time.Duration)

func realSleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// retryable is a busy or failing platform or a network failure.
func retryable(err error) bool {
	var ge *meta.GraphError
	if errors.As(err, &ge) {
		return ge.RateLimited() || ge.Status >= 500
	}
	var ye *google.YouTubeError
	if errors.As(err, &ye) {
		return ye.Retryable()
	}
	var oe *ProfileError
	if errors.As(err, &oe) {
		// A network failure or a bare 5xx; the gbp client's coded answers are final.
		return oe.Status == 0 || (oe.Status >= 500 && oe.Code == "")
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// withRetry runs fn up to retryAttempts times while it fails with a retryable error.
func withRetry(ctx context.Context, sleep sleeper, fn func() error) error {
	if sleep == nil {
		sleep = realSleep
	}
	var err error
	for i := 1; i <= retryAttempts; i++ {
		if err = fn(); err == nil || !retryable(err) || ctx.Err() != nil || i == retryAttempts {
			return err
		}
		wait := time.Second << (i - 1)
		sleep(ctx, wait+time.Duration(rand.Int64N(int64(wait/4)+1)))
	}
	return err
}
