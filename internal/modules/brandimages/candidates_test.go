package brandimages

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// A page that fails with a server error is tried once more after a short pause; a missing page is
// not tried again; a page that keeps failing gives up after pageAttempts tries.
func TestFetchPageBoundedRetry(t *testing.T) {
	old := pageBackoff
	pageBackoff = time.Millisecond
	defer func() { pageBackoff = old }()

	var flaky, missing, down atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/flaky", func(w http.ResponseWriter, r *http.Request) {
		if flaky.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<p>ok</p>"))
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		missing.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/down", func(w http.ResponseWriter, r *http.Request) {
		down.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	svc := NewService(nil, nil, DefaultConfig(), zap.NewNop())
	svc.web = srv.Client()
	ctx := context.Background()

	if body, err := svc.fetchPage(ctx, srv.URL+"/flaky"); err != nil || body != "<p>ok</p>" || flaky.Load() != 2 {
		t.Fatalf("flaky: body %q, err %v, tries %d", body, err, flaky.Load())
	}
	if _, err := svc.fetchPage(ctx, srv.URL+"/missing"); err == nil || missing.Load() != 1 {
		t.Fatalf("missing: err %v, tries %d", err, missing.Load())
	}
	if _, err := svc.fetchPage(ctx, srv.URL+"/down"); err == nil || down.Load() != pageAttempts {
		t.Fatalf("down: err %v, tries %d", err, down.Load())
	}
}

func TestKeyInLink(t *testing.T) {
	tid := uuid.New()
	key := Prefix(tid) + "photo-1.jpg"
	cases := map[string]string{
		"https://r2.example.com/bucket/" + key + "?X-Amz-Signature=abc": key,
		"https://media.example.com/media/" + key + "?exp=1&sig=2":       key,
		"https://r2.example.com/bucket/" + Prefix(uuid.New()) + "x.jpg": "",
		"https://shop.example.com/photo-1.jpg":                         "",
		"https://r2.example.com/bucket/" + Prefix(tid):                  "",
		"::not a link":                                                  "",
	}
	for link, want := range cases {
		if got := KeyInLink(link, tid); got != want {
			t.Errorf("KeyInLink(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestJoinPagesKeepsFirstOfRepeats(t *testing.T) {
	got := joinPages([]string{"https://shop.example.com/p/soap", " "}, []string{"https://shop.example.com/", "https://shop.example.com/p/soap"})
	if len(got) != 2 || got[0] != "https://shop.example.com/p/soap" {
		t.Fatalf("joinPages: %v", got)
	}
}
