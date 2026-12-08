package inbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Messenger is asked for name, Instagram for username and name; an Instagram username wins and
// gets its @.
func TestGraphSenderName(t *testing.T) {
	var path, fields, token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, fields, token = r.URL.Path, r.URL.Query().Get("fields"), r.URL.Query().Get("access_token")
		if fields == "name" {
			_, _ = w.Write([]byte(`{"name":"Tracey Wairimu","id":"PS1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"username":"hadia.frica","name":"Hadia","id":"IG1"}`))
	}))
	defer srv.Close()
	g := NewGraph(srv.URL + "/v26.0")
	ctx := context.Background()

	name, err := g.SenderName(ctx, "facebook", "PS1", "page-token")
	if err != nil || name != "Tracey Wairimu" || path != "/v26.0/PS1" || token != "page-token" {
		t.Fatalf("messenger: %q %v %s %s", name, err, path, token)
	}
	name, err = g.SenderName(ctx, "instagram", "IG1", "page-token")
	if err != nil || name != "@hadia.frica" || fields != "username,name" {
		t.Fatalf("instagram: %q %v %s", name, err, fields)
	}
	if _, err := g.SenderName(ctx, "facebook", "", "t"); err == nil {
		t.Fatal("no sender id must fail before any call")
	}
}
