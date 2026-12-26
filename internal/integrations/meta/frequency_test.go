package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Frequency is read as one total over the window, never per day (reach is not a sum of days).
func TestCampaignFrequency(t *testing.T) {
	var q url.Values
	var path string
	body := `{"data":[{"reach":"1200","frequency":"3.45"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, path = r.URL.Query(), r.URL.Path
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	from, to := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	f, err := c.CampaignFrequency(context.Background(), "tok", "c1", from, to)
	if err != nil || f != 3.45 {
		t.Fatalf("frequency %v, err %v", f, err)
	}
	if !strings.HasSuffix(path, "/c1/insights") || q.Get("fields") != "reach,frequency" || q.Get("time_increment") != "" ||
		q.Get("time_range") != `{"since":"2026-12-19","until":"2026-12-25"}` {
		t.Fatalf("path %s query %v", path, q)
	}
	body = `{"data":[]}`
	if f, err := c.CampaignFrequency(context.Background(), "tok", "c1", from, to); err != nil || f != 0 {
		t.Fatalf("no row is 0: %v %v", f, err)
	}
}
