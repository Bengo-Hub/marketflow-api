package publishing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeYouTube is a Data API that decodes the exact request shapes MarketFlow sends.
func fakeYouTube(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("token %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/playlists":
			q := r.URL.Query()
			if q.Get("mine") != "true" || q.Get("maxResults") != "50" || !strings.Contains(q.Get("part"), "snippet") {
				t.Errorf("list query %v", q)
			}
			if q.Get("pageToken") == "" {
				_, _ = w.Write([]byte(`{"nextPageToken":"p2","items":[{"id":"PL1","snippet":{"title":"Gifts"},"status":{"privacyStatus":"public"},"contentDetails":{"itemCount":3}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"PL2","snippet":{"title":"Weddings"}}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			var body struct {
				Snippet struct {
					Title string `json:"title"`
				} `json:"snippet"`
				Status struct {
					PrivacyStatus string `json:"privacyStatus"`
				} `json:"status"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Snippet.Title != "Hadia" || body.Status.PrivacyStatus != "public" ||
				r.URL.Query().Get("part") != "snippet,status" {
				t.Errorf("new playlist body %+v", body)
			}
			_, _ = w.Write([]byte(`{"id":"PLNEW"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/playlistItems":
			var body struct {
				Snippet struct {
					PlaylistID string `json:"playlistId"`
					ResourceID struct {
						Kind    string `json:"kind"`
						VideoID string `json:"videoId"`
					} `json:"resourceId"`
				} `json:"snippet"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Snippet.ResourceID.Kind != "youtube#video" || body.Snippet.ResourceID.VideoID != "vid12345678" {
				t.Errorf("playlist item body %+v", body)
			}
			if body.Snippet.PlaylistID == "PLBAD" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"no","errors":[{"reason":"playlistForbidden"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"item"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	return srv, func() int { mu.Lock(); defer mu.Unlock(); return calls }
}

func TestListPlaylistsPages(t *testing.T) {
	srv, _ := fakeYouTube(t)
	defer srv.Close()
	list, err := ListPlaylists(context.Background(), srv.Client(), srv.URL, "tok")
	if err != nil || len(list) != 2 || list[0].ID != "PL1" || list[0].Items != 3 || list[1].Title != "Weddings" {
		t.Fatalf("%v %+v", err, list)
	}
}

func TestAddToPlaylistsAfterUploadOnce(t *testing.T) {
	srv, calls := fakeYouTube(t)
	defer srv.Close()
	y := &YouTubeShorts{APIBase: srv.URL, Privacy: "public", HTTP: srv.Client()}
	post := Post{YouTube: &YouTubeOptions{PlaylistIDs: []string{"PL1", "PLBAD"}, NewPlaylist: "Hadia"}}
	st, err := y.Finish(context.Background(), Account{Token: "tok"}, post, UploadState{ExternalID: "vid12345678"})
	if err != nil {
		t.Fatal(err)
	}
	if st.NewPlaylistID != "PLNEW" || len(st.Playlists) != 3 || len(st.PlaylistErrors) != 1 {
		t.Fatalf("%+v", st)
	}
	n := calls()
	// A retried Finish sends nothing again.
	if _, err := y.Finish(context.Background(), Account{Token: "tok"}, post, st); err != nil || calls() != n {
		t.Fatalf("retry sent %d more calls", calls()-n)
	}
}

func TestYouTubeOptionsClean(t *testing.T) {
	if o, err := (&YouTubeOptions{}).clean(); o != nil || err != nil {
		t.Fatal("empty options")
	}
	if _, err := (&YouTubeOptions{PlaylistIDs: []string{"bad id!"}}).clean(); err == nil {
		t.Fatal("bad id accepted")
	}
	if _, err := (&YouTubeOptions{PlaylistIDs: []string{"a1", "a2", "a3", "a4", "a5"}, NewPlaylist: "x"}).clean(); err == nil {
		t.Fatal("six playlists accepted")
	}
	o, err := (&YouTubeOptions{PlaylistIDs: []string{"PL1", "PL1"}, NewPlaylist: " <Gifts> "}).clean()
	if err != nil || len(o.PlaylistIDs) != 1 || o.NewPlaylist != "Gifts" {
		t.Fatalf("%v %+v", err, o)
	}
}
