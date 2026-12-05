package publishing

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// When Meta cannot pull the hosted file (2026-12-05: our media host's robots.txt blocks its
// fetcher), the video's bytes go to the same upload session with offset 0 and file_size.
func TestFacebookUploadFallsBackToBytes(t *testing.T) {
	video := []byte("fake mp4 bytes")
	var gotBody []byte
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/v.mp4":
			_, _ = w.Write(video)
		case "/upload":
			if r.Header.Get("file_url") != "" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"debug_info":{"type":"FileUrlProcessingError","message":"Unable to fetch media from URL, got status code: 403 Restricted by robots.txt"}}`))
				return
			}
			gotHeaders = r.Header.Clone()
			gotBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fb := NewFacebookReels(srv.URL)
	st, err := fb.Upload(context.Background(), Account{Token: "tok"}, Video{URL: srv.URL + "/media/v.mp4", Bytes: int64(len(video))},
		UploadState{SessionURI: srv.URL + "/upload"})
	if err != nil || st.Offset != int64(len(video)) {
		t.Fatalf("upload: %+v %v", st, err)
	}
	if string(gotBody) != string(video) || gotHeaders.Get("offset") != "0" || gotHeaders.Get("file_size") != "14" || gotHeaders.Get("Authorization") != "OAuth tok" {
		t.Fatalf("bytes upload: %q %v", gotBody, gotHeaders)
	}
}
