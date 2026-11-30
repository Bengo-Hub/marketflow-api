package publishing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The update must carry every status field YouTube returned (it resets omitted ones) with only
// selfDeclaredMadeForKids changed.
func TestYouTubeSetMadeForKidsKeepsTheRestOfTheStatus(t *testing.T) {
	var put map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		switch r.Method {
		case http.MethodGet:
			if r.URL.Path != "/videos" || r.URL.Query().Get("part") != "status" || r.URL.Query().Get("id") != "v1" {
				t.Errorf("list %s", r.URL)
			}
			_, _ = w.Write([]byte(`{"items":[{"status":{"privacyStatus":"public","embeddable":true,"license":"youtube","publicStatsViewable":true,"selfDeclaredMadeForKids":true,"madeForKids":true,"containsSyntheticMedia":true}}]}`))
		case http.MethodPut:
			if r.URL.Query().Get("part") != "status" {
				t.Errorf("update %s", r.URL)
			}
			_ = json.NewDecoder(r.Body).Decode(&put)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	y := NewYouTubeShorts(srv.URL, srv.URL, "public")
	if err := y.SetMadeForKids(context.Background(), Account{Token: "tok"}, "v1", false); err != nil {
		t.Fatal(err)
	}
	st, _ := put["status"].(map[string]any)
	if put["id"] != "v1" || st["privacyStatus"] != "public" || st["selfDeclaredMadeForKids"] != false ||
		st["embeddable"] != true || st["license"] != "youtube" || st["publicStatsViewable"] != true || st["containsSyntheticMedia"] != true {
		t.Fatalf("update body = %v", put)
	}
	if _, ok := st["madeForKids"]; ok {
		t.Fatal("madeForKids is read-only and must not be sent")
	}
}

func TestYouTubeSetMadeForKidsGoneVideo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	y := NewYouTubeShorts(srv.URL, srv.URL, "public")
	if err := y.SetMadeForKids(context.Background(), Account{Token: "tok"}, "gone", false); err != ErrAlreadyGone {
		t.Fatalf("err = %v, want ErrAlreadyGone", err)
	}
}
