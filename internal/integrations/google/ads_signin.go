package google

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A person can take MarketFlow's access away at Google at any moment, and disconnecting one Google
// product used to do it for all of them (owner, 2026-12-28: "google ads 401: Request had invalid
// authentication credentials"). The stored access token then looks good for up to an hour while
// Google refuses it. A refused token is renewed once: when that works the call is repeated, and
// when Google says the sign-in is over the answer says what to do.

// ErrSignInEnded means Google no longer accepts the account's stored sign-in.
var ErrSignInEnded = errors.New("Google ended MarketFlow's access. Connect Google Ads again in Settings, Integrations")

// signInError is ErrSignInEnded with Google's refusal behind it.
type signInError struct{ cause error }

func (e *signInError) Error() string   { return ErrSignInEnded.Error() }
func (e *signInError) Unwrap() []error { return []error{ErrSignInEnded, e.cause} }

// asSignInEnded turns a refused refresh into ErrSignInEnded; any other error stays as it is.
func asSignInEnded(err error) error {
	var te *TokenError
	if errors.Is(err, ErrNoRefreshToken) || (errors.As(err, &te) && te.Revoked()) {
		return &signInError{cause: err}
	}
	return err
}

// signIn renews one caller's access token, at most once however many of its calls are refused.
type signIn struct {
	renew func(ctx context.Context) (string, error)

	mu    sync.Mutex
	done  bool
	token string
	err   error
}

// current is the renewed token, else the one the caller started with.
func (s *signIn) current(first string) string {
	if s == nil {
		return first
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" {
		return s.token
	}
	return first
}

func (s *signIn) again(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.done {
		s.token, s.err = s.renew(ctx)
		// A page that was closed mid-way says nothing about the sign-in: the next call may ask again.
		s.done = ctx.Err() == nil
	}
	return s.token, s.err
}

// Ads is the Google Ads caller of a connected account, with the platform row's settings (extra).
// LoginCustomerID is the platform's manager until the caller sets the account's own.
func (t *Tokens) Ads(ctx context.Context, hc *http.Client, extra map[string]string, acc *ent.ConnectedAccount) (Ads, error) {
	tok, err := t.AccessToken(ctx, acc)
	if err != nil {
		return Ads{}, asSignInEnded(err)
	}
	a := AdsFromSettings(hc, extra, tok)
	a.signIn = &signIn{renew: func(ctx context.Context) (string, error) { return t.Refresh(ctx, acc) }}
	return a, nil
}
