package meta

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// The fields this app already has on the Page are kept, another app's are not sent, and a Page
// that already sends leads is left alone.
func TestSubscribePageLeads(t *testing.T) {
	var posted url.Values
	existing := `{"data":[{"id":"other","subscribed_fields":["messages"]},{"id":"app1","subscribed_fields":["feed"]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v27.0/app":
			_, _ = w.Write([]byte(`{"id":"app1"}`))
		case r.URL.Path == "/v27.0/pg1/subscribed_apps" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(existing))
		case r.URL.Path == "/v27.0/pg1/subscribed_apps" && r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			posted, _ = url.ParseQuery(string(b))
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()

	if err := c.SubscribePageLeads(ctx, "ptok", "pg1"); err != nil {
		t.Fatal(err)
	}
	if got := posted.Get("subscribed_fields"); got != "feed,leadgen,messages,messaging_postbacks" {
		t.Fatalf("subscribed_fields %q", got)
	}

	posted = nil
	existing = `{"data":[{"id":"app1","subscribed_fields":["leadgen","feed","messages","messaging_postbacks"]}]}`
	if err := c.SubscribePageLeads(ctx, "ptok", "pg1"); err != nil || posted != nil {
		t.Fatalf("already subscribed: err %v, posted %v", err, posted)
	}
	if err := c.SubscribePageLeads(ctx, "", "pg1"); err == nil {
		t.Fatal("a missing Page token must be refused before any call")
	}
}
