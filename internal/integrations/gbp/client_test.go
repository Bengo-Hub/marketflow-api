package gbp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Contract with ordering-backend 2e50d91 (docs/integrations.md "Business Profile for other
// services"): the exact JSON ordering writes decodes into these types.
func TestReviewsContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" {
			t.Errorf("key header %q", r.Header.Get("X-API-Key"))
		}
		if r.URL.Path != "/api/v1/s2s/hadia/google/reviews" || r.URL.Query().Get("since") != "2026-12-01T00:00:00Z" || r.URL.Query().Get("page_token") != "p2" {
			t.Errorf("request %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"reviews":[{"id":"r1","stars":5,"text":"Great","author_name":"Amina","create_time":"2026-12-02T10:00:00Z","update_time":"2026-12-02T10:00:00Z","reply":null},
			{"id":"r2","stars":2,"text":"Late","author_name":"Otieno","create_time":"2026-12-03T10:00:00Z","update_time":"2026-12-04T10:00:00Z","reply":{"comment":"Sorry","update_time":"2026-12-04T11:00:00Z"}}],
			"next_page_token":"","total":2,"average_rating":3.5}`))
	}))
	defer srv.Close()
	page, err := Client{Base: srv.URL, Key: "k"}.Reviews(context.Background(), "hadia", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "p2")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Reviews) != 2 || page.Reviews[0].Stars != 5 || page.Reviews[0].Reply != nil || page.Reviews[1].Reply.Comment != "Sorry" || page.AverageRating != 3.5 {
		t.Fatalf("%+v", page)
	}
}

func TestStatusAndErrors(t *testing.T) {
	answer := ""
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["comment"] != "Thank you" || r.URL.Path != "/api/v1/s2s/hadia/google/reviews/r1/reply" {
				t.Errorf("reply %s %v", r.URL.Path, b)
			}
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := Client{Base: srv.URL, Key: "k"}

	answer = `{"configured":true,"connected":true,"status":"connected","place_id":"ChIJ1","location_id":"accounts/1/locations/2","location_name":"Hadia","review_url":"https://search.google.com/local/writereview?placeid=ChIJ1"}`
	st, err := c.Status(context.Background(), "hadia")
	if err != nil || !st.Connected || st.PlaceID != "ChIJ1" || st.LocationID != "accounts/1/locations/2" {
		t.Fatalf("%+v %v", st, err)
	}

	answer, code = `{"status":"replied"}`, http.StatusOK
	if err := c.ReplyTo(context.Background(), "hadia", "r1", "Thank you"); err != nil {
		t.Fatal(err)
	}

	answer, code = `{"code":"gbp_not_approved","error":"Business Profile API access not granted"}`, http.StatusServiceUnavailable
	if _, err := c.Status(context.Background(), "hadia"); !NotApproved(err) || NotConnected(err) {
		t.Fatalf("not approved: %v", err)
	}
	answer, code = `{"code":"reconnect","error":"Google refused the token","status":"reconnect"}`, http.StatusConflict
	if _, err := c.Status(context.Background(), "hadia"); !NotConnected(err) {
		t.Fatalf("reconnect: %v", err)
	}
}
