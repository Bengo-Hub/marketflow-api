package google

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The update sends back every writable field read before, so YouTube clears nothing, and never
// sends the title.
func TestChannelBrandingKeepsTheOtherFields(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"items":[{"brandingSettings":{"channel":{"title":"Loaf","description":"old","keywords":"bread",` +
				`"country":"KE","defaultLanguage":"sw","unsubscribedTrailer":"abc"}}}]}`))
			return
		}
		if r.URL.Query().Get("part") != "brandingSettings" {
			t.Errorf("part %q", r.URL.Query().Get("part"))
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	ctx := context.Background()
	b, err := GetChannelBranding(ctx, srv.Client(), srv.URL, "tok", "UC1")
	if err != nil || b.Description != "old" || b.Keywords != "bread" {
		t.Fatalf("%+v %v", b, err)
	}
	b.Description = "Fresh bread in Busia"
	if err := UpdateChannelBranding(ctx, srv.Client(), srv.URL, "tok", "UC1", b); err != nil {
		t.Fatal(err)
	}
	ch := sent["brandingSettings"].(map[string]any)["channel"].(map[string]any)
	if sent["id"] != "UC1" || ch["description"] != "Fresh bread in Busia" || ch["keywords"] != "bread" ||
		ch["country"] != "KE" || ch["defaultLanguage"] != "sw" || ch["unsubscribedTrailer"] != "abc" {
		t.Fatalf("sent %v", sent)
	}
	if _, ok := ch["title"]; ok {
		t.Fatal("the title was sent")
	}
}

func TestChannelBrandingError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"quotaExceeded"}}`))
	}))
	defer srv.Close()
	_, err := GetChannelBranding(context.Background(), srv.Client(), srv.URL, "tok", "UC1")
	ye, ok := err.(*YouTubeError)
	if !ok || ye.Status != http.StatusForbidden || ye.Retryable() {
		t.Fatalf("%v", err)
	}
}
