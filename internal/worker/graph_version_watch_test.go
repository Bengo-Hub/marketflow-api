package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestNextGraphVersion(t *testing.T) {
	for in, want := range map[string]string{"v27.0": "v28.0", "v9.0": "v10.0", "bad": "", "": ""} {
		if got := nextGraphVersion(in); got != want {
			t.Errorf("nextGraphVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// The watch reads which version answered: the next one means Meta has released it, and the platform
// owner is told once. A version that does not exist yet is answered by an old one, even with 200.
func TestGraphVersionWatchFindsANewerVersion(t *testing.T) {
	released := map[string]bool{"/v28.0/app": true}
	var query string
	named := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		if released[r.URL.Path] {
			w.Header().Set(graphVersionHeader, "v28.0")
			w.WriteHeader(http.StatusBadRequest) // no token was sent
			_, _ = w.Write([]byte(`{"error":{"message":"An active access token must be used","code":2500}}`))
			return
		}
		if named {
			w.Header().Set(graphVersionHeader, "v21.0")
		}
		_, _ = w.Write([]byte(`{"id":"1"}`))
	}))
	defer srv.Close()

	var told []string
	w := &GraphVersionWatch{graphRoot: srv.URL, current: "v27.0", hc: srv.Client(), logger: zap.NewNop(),
		tell: func(_ context.Context, current, newer string) { told = append(told, current+">"+newer) }}

	newer, err := w.check(context.Background())
	if err != nil || newer != "v28.0" || query != "" {
		t.Fatalf("newer %q err %v query %q", newer, err, query)
	}
	w.tick(context.Background())
	if strings.Join(told, ",") != "v27.0>v28.0" {
		t.Fatalf("told %v", told)
	}

	w.current = "v28.0"
	told = nil
	if newer, err := w.check(context.Background()); err != nil || newer != "" {
		t.Fatalf("on the newest version: %q %v", newer, err)
	}
	w.tick(context.Background())
	if len(told) != 0 {
		t.Fatalf("nothing to tell, told %v", told)
	}

	named = false
	if _, err := w.check(context.Background()); err == nil {
		t.Fatal("an answer that names no version must be an error, not a silent pass")
	}
}
