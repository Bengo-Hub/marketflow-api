package adsetup

import (
	"context"
	"errors"
	"net/http"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

var (
	// errStopped is the answer of work that ended without a result.
	errStopped = errors.New("the work stopped before it was finished")
	// errBusy: an earlier press is still being worked on, and a second one would send everything twice.
	errBusy = errors.New("MarketFlow is still working on this. The result shows here by itself, usually within a few minutes")
)

// inTime runs work that waits for an ad platform, and waits for it no longer than the setting
// ads_setup.answer_wait. The page is cut off after 60 seconds, while sending pictures to Google can
// take minutes: on 2026-12-31 "Try again" added everything it should and still showed an error 504.
// Work that is not done in time goes on by itself, up to accountBudget, and saves its own result;
// finished is then false and the route answers 202 with "working": true. One account takes one press
// at a time (errBusy).
func inTime[T any](h *Handler, w http.ResponseWriter, r *http.Request, a *ent.ConnectedAccount, name string,
	work func(ctx context.Context) (T, error)) (out T, finished bool, err error) {
	return inTimeFor(h, w, r, a.TenantID, "marketflow:ads-by-hand:"+a.ID.String(), name, work, nil)
}

// inTimeFor is inTime with its own lock, for work that does not have to wait for the whole account.
// late hears of a refusal that came after the page had its answer; nil for work that keeps its own.
func inTimeFor[T any](h *Handler, w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, lock, name string,
	work func(ctx context.Context) (T, error), late func(ctx context.Context, err error)) (out T, finished bool, err error) {
	type result struct {
		out T
		err error
	}
	release := func() {}
	if h.Lock != nil {
		free, held, lockErr := h.Lock(r.Context(), lock, accountBudget+time.Minute)
		switch {
		case lockErr != nil:
			h.Logger.Warn("ads set-up: no lock, going on without", zap.String("work", name), zap.Error(lockErr))
		case !held:
			return out, true, errBusy
		default:
			release = free
		}
	}
	wait := LoadConfig(r.Context(), h.DB, tenantID).AnswerWait
	httpapi.AllowLongWork(w, wait+10*time.Second)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), accountBudget)
	done := make(chan result, 1)
	go func() {
		defer cancel()
		res := result{err: errStopped}
		defer func() { done <- res }()
		defer release()
		defer sharedcache.Recover(h.Logger, name)
		v, workErr := work(ctx)
		res = result{v, workErr}
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case res := <-done:
		return res.out, true, res.err
	case <-t.C:
		if late != nil {
			go func() {
				defer sharedcache.Recover(h.Logger, name)
				if res := <-done; res.err != nil {
					ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
					defer cancel()
					late(ctx, res.err)
				}
			}()
		}
		return out, false, nil
	}
}
