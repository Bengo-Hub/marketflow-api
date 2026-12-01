package publishing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// An approved upload for Google Ads goes unlisted whatever the uploader's default, and the options
// cleaner keeps only a known privacy (plan M2).
func TestYouTubeUnlistedForGoogleAds(t *testing.T) {
	var status map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Status map[string]any `json:"status"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		status = body.Status
		w.Header().Set("Location", "https://upload.test/session")
	}))
	defer srv.Close()
	y := NewYouTubeShorts(srv.URL, srv.URL, "public")
	y.HTTP = srv.Client()
	opts, err := (&YouTubeOptions{Privacy: "unlisted", KeepShape: true}).clean()
	if err != nil || opts == nil || !opts.KeepShape {
		t.Fatalf("clean %+v %v", opts, err)
	}
	if _, err := y.Start(context.Background(), Account{Token: "t"}, Video{Bytes: 10}, Post{Caption: "Ad", YouTube: opts}); err != nil {
		t.Fatal(err)
	}
	if status["privacyStatus"] != "unlisted" {
		t.Fatalf("privacy %v", status["privacyStatus"])
	}
	if o, _ := (&YouTubeOptions{Privacy: "secret"}).clean(); o != nil {
		t.Fatalf("an unknown privacy was kept: %+v", o)
	}
}
