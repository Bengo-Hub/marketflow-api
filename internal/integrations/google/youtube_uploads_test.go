package google

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// The channel's uploads, private videos left out, in two read calls with the channel's token.
func TestChannelUploads(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/channels":
			_, _ = w.Write([]byte(`{"items":[{"contentDetails":{"relatedPlaylists":{"uploads":"UU123"}}}]}`))
		case "/playlistItems":
			_, _ = w.Write([]byte(`{"items":[{"contentDetails":{"videoId":"v1"},"status":{"privacyStatus":"public"}},` +
				`{"contentDetails":{"videoId":"v2"},"status":{"privacyStatus":"private"}},{"contentDetails":{"videoId":"v3"},"status":{"privacyStatus":"unlisted"}}]}`))
		}
	}))
	defer srv.Close()
	got, err := ChannelUploads(context.Background(), srv.Client(), srv.URL, "tok", "UC123", 10)
	if err != nil || !reflect.DeepEqual(got, []string{"v1", "v3"}) {
		t.Fatalf("got %v %v", got, err)
	}
	if len(paths) != 2 || !strings.Contains(paths[0], "id=UC123") || !strings.Contains(paths[1], "playlistId=UU123") {
		t.Fatalf("calls %v", paths)
	}
	if _, err := ChannelUploads(context.Background(), srv.Client(), srv.URL, "bad", "UC123", 10); err == nil {
		t.Fatal("a refused token is an error, so the caller keeps its own videos")
	}
}
