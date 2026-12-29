package google

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// signInServer accepts only the token "new" and counts the calls it got.
func signInServer(t *testing.T, calls *int) Ads {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if r.Header.Get("Authorization") != "Bearer new" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Request had invalid authentication credentials."}}`))
			return
		}
		_, _ = w.Write([]byte(`{"resourceNames":["customers/1"]}`))
	}))
	t.Cleanup(srv.Close)
	return Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "old"}
}

// A stored token Google no longer takes is renewed once, and every later call uses the new one.
func TestAdsRenewsARefusedToken(t *testing.T) {
	calls, renews := 0, 0
	ads := signInServer(t, &calls)
	ads.signIn = &signIn{renew: func(context.Context) (string, error) { renews++; return "new", nil }}
	for range 2 {
		ids, err := ads.AccessibleCustomers(context.Background())
		if err != nil || len(ids) != 1 {
			t.Fatalf("ids=%v err=%v", ids, err)
		}
	}
	if renews != 1 || calls != 3 {
		t.Fatalf("renews=%d calls=%d, want 1 and 3 (refused, repeated, next)", renews, calls)
	}
}

// A sign-in Google ended says what to do, not "401", and is asked for only once.
func TestAdsSaysTheSignInEnded(t *testing.T) {
	calls, renews := 0, 0
	ads := signInServer(t, &calls)
	ads.signIn = &signIn{renew: func(context.Context) (string, error) {
		renews++
		return "", &TokenError{Code: "invalid_grant"}
	}}
	for range 2 {
		_, err := ads.AccessibleCustomers(context.Background())
		var te *TokenError
		if !errors.Is(err, ErrSignInEnded) || !errors.As(err, &te) || !strings.Contains(err.Error(), "Connect Google Ads again") {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "invalid_grant") {
			t.Fatalf("a code reached the reader: %v", err)
		}
	}
	if renews != 1 {
		t.Fatalf("renews=%d, want 1", renews)
	}
}

// Google not answering the renewal says nothing about the sign-in: its first refusal stands.
func TestAdsKeepsTheRefusalWhenRenewalFails(t *testing.T) {
	calls := 0
	ads := signInServer(t, &calls)
	ads.signIn = &signIn{renew: func(context.Context) (string, error) { return "", errors.New("no route") }}
	_, err := ads.AccessibleCustomers(context.Background())
	var ae *AdsError
	if errors.Is(err, ErrSignInEnded) || !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized {
		t.Fatalf("err = %v", err)
	}
	// Without a way to renew, the refusal comes back as it is.
	ads.signIn = nil
	if _, err = ads.AccessibleCustomers(context.Background()); !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized {
		t.Fatalf("err = %v", err)
	}
}
