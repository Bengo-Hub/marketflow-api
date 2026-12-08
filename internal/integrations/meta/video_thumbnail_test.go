package meta

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The preferred thumbnail wins, else the first; none yet means the video is still processing.
func TestVideoThumbnail(t *testing.T) {
	body := `{"data":[{"uri":"https://t/1.jpg"},{"uri":"https://t/2.jpg","is_preferred":true}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v27.0/vid1/thumbnails" || r.URL.Query().Get("access_token") != "tok" {
			t.Errorf("request %s", r.URL)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()

	if u, err := c.VideoThumbnail(ctx, "tok", "vid1"); err != nil || u != "https://t/2.jpg" {
		t.Fatalf("preferred: %q %v", u, err)
	}
	body = `{"data":[{"uri":"https://t/1.jpg"}]}`
	if u, err := c.VideoThumbnail(ctx, "tok", "vid1"); err != nil || u != "https://t/1.jpg" {
		t.Fatalf("first: %q %v", u, err)
	}
	body = `{"data":[]}`
	if _, err := c.VideoThumbnail(ctx, "tok", "vid1"); !errors.Is(err, ErrThumbnailNotReady) {
		t.Fatalf("processing: %v", err)
	}
}
