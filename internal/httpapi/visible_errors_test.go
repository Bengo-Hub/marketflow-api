package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A browser reads the platform's reason: the proxy keeps the body of a 424, not of a 502. Our own
// services still get the 502 they retry on.
func TestVisibleErrors(t *testing.T) {
	var deadline error
	h := VisibleErrors(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
		if r.URL.Path == "/ok" {
			JSON(w, http.StatusOK, map[string]string{"a": "b"})
			return
		}
		Error(w, http.StatusBadGateway, "platform_refused", "Meta said no", nil)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, tc := range []struct {
		path, origin string
		want         int
	}{
		{"/x", "https://marketflow.example.com", http.StatusFailedDependency},
		{"/x", "", http.StatusBadGateway},
		{"/ok", "https://marketflow.example.com", http.StatusOK},
	} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+tc.path, http.NoBody)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want || tc.want != http.StatusOK && !strings.Contains(string(b), "Meta said no") {
			t.Errorf("%s from %q: %d %s", tc.path, tc.origin, resp.StatusCode, b)
		}
		if deadline != nil {
			t.Errorf("a longer write deadline must still be possible: %v", deadline)
		}
	}
}
