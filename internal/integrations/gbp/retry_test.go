package gbp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func fastRetries(t *testing.T) {
	old := retryBase
	retryBase = time.Millisecond
	t.Cleanup(func() { retryBase = old })
}

// A busy ordering (502 with no code) is tried again and the third try's answer is used.
func TestRetryRecovers(t *testing.T) {
	fastRetries(t)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
			return
		}
		_, _ = w.Write([]byte(`{"connected":true}`))
	}))
	defer srv.Close()
	st, err := Client{Base: srv.URL, Key: "k"}.Status(context.Background(), "t")
	if err != nil || !st.Connected || n.Load() != 3 {
		t.Fatalf("%+v %v after %d calls", st, err, n.Load())
	}
}

// After Attempts failures the call gives up with the last error.
func TestRetryGivesUp(t *testing.T) {
	fastRetries(t)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	_, err := Client{Base: srv.URL, Key: "k"}.Status(context.Background(), "t")
	if err == nil || n.Load() != Attempts {
		t.Fatalf("err %v after %d calls", err, n.Load())
	}
}

// gbp_not_approved, a not connected answer and google_error are final; a POST is sent once.
func TestNoRetryForFinalAnswers(t *testing.T) {
	fastRetries(t)
	for _, tc := range []struct {
		body   string
		status int
		post   bool
	}{
		{`{"code":"gbp_not_approved","error":"x"}`, http.StatusServiceUnavailable, false},
		{`{"code":"not_connected","error":"x"}`, http.StatusConflict, false},
		{`{"code":"google_error","error":"x"}`, http.StatusBadGateway, false},
		{`bad gateway`, http.StatusBadGateway, true},
	} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		c := Client{Base: srv.URL, Key: "k"}
		var err error
		if tc.post {
			_, err = c.CreatePost(context.Background(), "t", PostInput{TopicType: "STANDARD", Summary: "Hi"})
		} else {
			_, err = c.Status(context.Background(), "t")
		}
		srv.Close()
		if err == nil || n.Load() != 1 {
			t.Fatalf("%s: err %v after %d calls", tc.body, err, n.Load())
		}
	}
}
