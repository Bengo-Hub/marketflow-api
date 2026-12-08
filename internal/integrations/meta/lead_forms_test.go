package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The form is read with the Page token, filtered by creation time and paged by cursor; the last
// page has no next cursor.
func TestFormLeads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v27.0/f1/leads" || q.Get("access_token") != "ptok" || !strings.Contains(q.Get("filtering"), `"value":1765152000`) {
			t.Errorf("request %s %v", r.URL.Path, q)
		}
		if q.Get("after") == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"L1","ad_id":"a1"}],"paging":{"cursors":{"after":"c2"},"next":"https://graph/next"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"L2"}],"paging":{"cursors":{"after":"c3"}}}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	since := time.Unix(1765152000, 0)

	got, next, err := c.FormLeads(context.Background(), "ptok", "f1", since, "")
	if err != nil || len(got) != 1 || got[0].AdID != "a1" || next != "c2" {
		t.Fatalf("page 1 %+v %q %v", got, next, err)
	}
	got, next, err = c.FormLeads(context.Background(), "ptok", "f1", since, next)
	if err != nil || len(got) != 1 || next != "" {
		t.Fatalf("page 2 %+v %q %v", got, next, err)
	}
	if _, _, err := c.FormLeads(context.Background(), "", "f1", since, ""); err == nil {
		t.Fatal("a missing token must be refused before any call")
	}
}
