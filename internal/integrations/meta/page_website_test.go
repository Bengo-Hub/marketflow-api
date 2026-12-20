package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The Page website call posts website= with the Page token to /{page-id}, nothing else.
func TestSetPageWebsiteRequest(t *testing.T) {
	var got url.Values
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got, path = r.PostForm, r.URL.Path
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	if err := c.SetPageWebsite(context.Background(), "page-token", "123", "https://app.example/p/acme"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, "/123") || got.Get("website") != "https://app.example/p/acme" || got.Get("access_token") != "page-token" {
		t.Fatalf("%s %v", path, got)
	}
	if err := c.SetPageWebsite(context.Background(), "t", "123", "http://insecure"); err == nil {
		t.Fatal("an http link was sent")
	}
}
