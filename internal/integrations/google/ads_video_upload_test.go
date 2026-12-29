package google

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The file goes to Google's own upload address in one request, unlisted, and its state is read by name.
func TestUploadVideo(t *testing.T) {
	var got struct {
		start  map[string]any
		file   string
		remove string
	}
	where := ""
	mux := http.NewServeMux()
	mux.HandleFunc("POST /resumable/upload/v26/customers/9918432533/youTubeVideoUploads:create", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got.start)
		if r.Header.Get("X-Goog-Upload-Command") != "start" || r.Header.Get("X-Goog-Upload-Header-Content-Length") != "9" || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("login-customer-id") != "77" {
			t.Errorf("start headers %v", r.Header)
		}
		w.Header().Set("X-Goog-Upload-Url", where)
	})
	mux.HandleFunc("PUT /up", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.file = string(b)
		if r.Header.Get("X-Goog-Upload-Command") != "upload, finalize" || r.ContentLength != 9 {
			t.Errorf("upload headers %v, length %d", r.Header, r.ContentLength)
		}
		_, _ = w.Write([]byte(`{"resourceName":"customers/9918432533/youTubeVideoUploads/5"}`))
	})
	mux.HandleFunc("POST /v26/customers/9918432533/googleAds:search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"youTubeVideoUpload":{"resourceName":"customers/9918432533/youTubeVideoUploads/5","videoId":"abc","state":"PROCESSED"}}]}`))
	})
	mux.HandleFunc("POST /v26/customers/9918432533/youTubeVideoUploads:remove", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.remove = string(b)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	where = srv.URL + "/up"
	ads := Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok", LoginCustomerID: "77"}
	ctx := context.Background()

	name, err := ads.UploadVideo(ctx, "991-843-2533", "Fresh <b>mint</b>", "", 9, strings.NewReader("mp4-bytes and more"))
	if err != nil || name != "customers/9918432533/youTubeVideoUploads/5" || got.file != "mp4-bytes" {
		t.Fatalf("name %q, file %q, err %v", name, got.file, err)
	}
	up, _ := got.start["you_tube_video_upload"].(map[string]any)
	if up["video_title"] != "Fresh bmint/b" || up["video_privacy"] != "UNLISTED" || up["video_description"] != nil {
		t.Fatalf("start body %v", got.start)
	}
	st, err := ads.VideoUploads(ctx, "9918432533", []string{name})
	if err != nil || st[name].VideoID != "abc" || st[name].State != VideoProcessed || st[name].Waiting() {
		t.Fatalf("state %+v %v", st, err)
	}
	if err := ads.RemoveVideoUpload(ctx, "9918432533", name); err != nil || !strings.Contains(got.remove, name) {
		t.Fatalf("remove %q %v", got.remove, err)
	}

	where = "https://elsewhere.example/up"
	got.file = ""
	if _, err := ads.UploadVideo(ctx, "9918432533", "x", "", 9, strings.NewReader("mp4-bytes")); err == nil || got.file != "" {
		t.Fatalf("sent a file to an address that is not Google's: %v", err)
	}
	if _, err := ads.UploadVideo(ctx, "9918432533", "x", "", 0, nil); err == nil {
		t.Fatal("an empty video was sent")
	}
}
