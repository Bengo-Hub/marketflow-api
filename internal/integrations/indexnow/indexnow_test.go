package indexnow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSubmitBodyAndRetry(t *testing.T) {
	retryBase = time.Millisecond
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Host, Key, KeyLocation string
			URLList                []string
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Host != "app.example.com" || b.Key != "abcdef12" || b.KeyLocation != "https://app.example.com/abcdef12.txt" || len(b.URLList) != 2 {
			t.Errorf("body %+v", b)
		}
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	err := Client{Endpoint: srv.URL, Key: "abcdef12"}.Submit(context.Background(), "https://app.example.com",
		[]string{"https://app.example.com/p/a", "https://app.example.com/f/b"})
	if err != nil || n.Load() != 2 {
		t.Fatalf("err %v after %d calls", err, n.Load())
	}
}

// After Attempts busy answers it gives up; a refused key is final at once.
func TestSubmitGivesUp(t *testing.T) {
	retryBase = time.Millisecond
	for status, want := range map[int]int32{http.StatusServiceUnavailable: Attempts, http.StatusForbidden: 1} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.WriteHeader(status)
		}))
		err := Client{Endpoint: srv.URL, Key: "abcdef12"}.Submit(context.Background(), "https://h.example", []string{"https://h.example/p/x"})
		srv.Close()
		if err == nil || n.Load() != want {
			t.Fatalf("%d: err %v after %d calls", status, err, n.Load())
		}
	}
}

func TestValidKey(t *testing.T) {
	if !ValidKey("a1b2-c3d4") || ValidKey("short") || ValidKey("has space1") || ValidKey("") {
		t.Fatal("key check")
	}
}
