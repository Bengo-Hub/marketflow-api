package gbp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

var tenantA = uuid.MustParse("83b580e7-44e1-471a-9854-7c163022ac4d")

type fakeConns struct {
	conn       *Connection
	configured bool
	tokenErr   error
}

func (f fakeConns) Configured(context.Context) bool { return f.configured }
func (f fakeConns) Find(context.Context, uuid.UUID) (*Connection, error) {
	return f.conn, nil
}
func (f fakeConns) AccessToken(context.Context, *Connection) (string, error) {
	return "tok", f.tokenErr
}

func connected() *Connection {
	return &Connection{ID: uuid.New(), TenantID: tenantA, Account: "accounts/1", Location: "accounts/1/locations/9",
		LocationName: "The Nook", PlaceID: "ChIJN1t_tDeuEmsRUsoyG83frY4", ReviewURL: WriteReviewURL("ChIJN1t_tDeuEmsRUsoyG83frY4")}
}

func fakeGoogle(t *testing.T, h http.HandlerFunc) (Client, func()) {
	t.Helper()
	retryBase = time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		h(w, r)
	}))
	hosts := Hosts{AccountMgmt: srv.URL + "/am", BusinessInfo: srv.URL + "/bi", V4: srv.URL + "/v4",
		Notifications: srv.URL + "/notif", Performance: srv.URL + "/perf"}
	return Client{API: API{Hosts: hosts}, Conns: fakeConns{conn: connected(), configured: true}}, srv.Close
}

func TestReviewsFromGoogle(t *testing.T) {
	c, done := fakeGoogle(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v4/accounts/1/locations/9/reviews" || r.URL.Query().Get("orderBy") != "updateTime desc" || r.URL.Query().Get("pageToken") != "p2" {
			t.Errorf("request %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"reviews":[
			{"reviewId":"r2","starRating":"TWO","comment":"Late","reviewer":{"displayName":"Otieno"},"createTime":"2026-12-03T10:00:00Z","updateTime":"2026-12-04T10:00:00Z","reviewReply":{"comment":"Sorry","updateTime":"2026-12-04T11:00:00Z"}},
			{"reviewId":"r1","starRating":"FIVE","comment":"Great","reviewer":{"displayName":"Amina"},"createTime":"2026-11-02T10:00:00Z","updateTime":"2026-11-02T10:00:00Z"}],
			"averageRating":3.5,"totalReviewCount":2,"nextPageToken":"p3"}`)
	})
	defer done()
	page, err := c.Reviews(context.Background(), tenantA.String(), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "p2")
	if err != nil {
		t.Fatal(err)
	}
	// r1 is older than since: the page stops there and drops the next token.
	if len(page.Reviews) != 1 || page.Reviews[0].Stars != 2 || page.Reviews[0].Reply.Comment != "Sorry" || page.NextPageToken != "" || page.Total != 2 {
		t.Fatalf("%+v", page)
	}
}

func TestStatusStates(t *testing.T) {
	ctx := context.Background()
	c := Client{Conns: fakeConns{configured: true}}
	st, err := c.Status(ctx, tenantA.String())
	if err != nil || st.Status != StateDisconnected || st.Connected || !st.Configured {
		t.Fatalf("%+v %v", st, err)
	}
	pick := connected()
	pick.Location = ""
	c.Conns = fakeConns{conn: pick, configured: true}
	if st, _ = c.Status(ctx, tenantA.String()); st.Status != StateNeedsLocation {
		t.Fatalf("%+v", st)
	}
	if _, err := c.Reviews(ctx, tenantA.String(), time.Time{}, ""); !NotConnected(err) {
		t.Fatalf("needs a location: %v", err)
	}
	exp := connected()
	exp.Expired = true
	c.Conns = fakeConns{conn: exp, configured: true}
	if st, _ = c.Status(ctx, tenantA.String()); st.Status != StateReconnect {
		t.Fatalf("%+v", st)
	}
	c.Conns = fakeConns{conn: connected(), configured: true}
	if st, _ = c.Status(ctx, tenantA.String()); !st.Connected || st.LocationID != "accounts/1/locations/9" || !strings.Contains(st.ReviewURL, "placeid=") {
		t.Fatalf("%+v", st)
	}
	c.Conns = fakeConns{conn: connected(), configured: true, tokenErr: ErrReconnect}
	if _, err := c.Location(ctx, tenantA.String()); !NotConnected(err) {
		t.Fatalf("revoked grant: %v", err)
	}
	if _, err := (Client{}).Status(ctx, tenantA.String()); err == nil {
		t.Fatal("no store is not_configured")
	}
}

func TestErrorsAndRetries(t *testing.T) {
	var calls atomic.Int32
	answer := http.StatusServiceUnavailable
	body := `{"error":{"message":"busy","status":"UNAVAILABLE"}}`
	c, done := fakeGoogle(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method == http.MethodGet && n == 3 && answer == http.StatusServiceUnavailable {
			_, _ = io.WriteString(w, `{"title":"The Nook"}`)
			return
		}
		w.WriteHeader(answer)
		_, _ = io.WriteString(w, body)
	})
	defer done()
	ctx := context.Background()
	loc, err := c.Location(ctx, tenantA.String())
	if err != nil || loc.Title != "The Nook" || calls.Load() != 3 {
		t.Fatalf("busy Google is tried 3 times: %v %d %+v", err, calls.Load(), loc)
	}
	calls.Store(0)
	if _, err := c.CreatePost(ctx, tenantA.String(), PostInput{TopicType: "STANDARD", Summary: "Hi"}); err == nil || calls.Load() != 1 {
		t.Fatalf("a POST is sent once: %v %d", err, calls.Load())
	}
	var e *Error
	if !asErr(err2(c.CreatePost(ctx, tenantA.String(), PostInput{TopicType: "STANDARD", Summary: "Hi"})), &e) || e.Code != "google_error" || e.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("%+v", e)
	}
	answer, body = http.StatusForbidden, `{"error":{"message":"My Business API has not been used in project 8045456297","status":"PERMISSION_DENIED"}}`
	calls.Store(0)
	if _, err := c.Location(ctx, tenantA.String()); !NotApproved(err) || calls.Load() != 1 {
		t.Fatalf("approval case is final: %v %d", err, calls.Load())
	}
	if _, err := c.CreatePost(ctx, tenantA.String(), PostInput{TopicType: "PRODUCT"}); err == nil || !strings.Contains(err.Error(), "invalid_request") {
		t.Fatalf("checked before Google: %v", err)
	}
}

func err2[T any](_ T, err error) error { return err }

func asErr(err error, e **Error) bool {
	x, ok := err.(*Error)
	*e = x
	return ok
}

func TestUpdateLocationKeepsOtherPhones(t *testing.T) {
	c, done := fakeGoogle(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"phoneNumbers":{"primaryPhone":"+254700000001","additionalPhones":["+254700000002"]}}`)
		case http.MethodPatch:
			if r.URL.Query().Get("updateMask") != "profile.description,phoneNumbers" || r.URL.Path != "/bi/locations/9" {
				t.Errorf("patch %s", r.URL)
			}
			var in map[string]map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["phoneNumbers"]["primaryPhone"] != "+254711111111" || in["phoneNumbers"]["additionalPhones"] == nil {
				t.Errorf("phones %v", in["phoneNumbers"])
			}
			_, _ = io.WriteString(w, `{"title":"The Nook","profile":{"description":"Cosy"}}`)
		}
	})
	defer done()
	d, p := "Cosy", "+254711111111"
	loc, err := c.UpdateLocation(context.Background(), tenantA.String(), LocationUpdate{Description: &d, PrimaryPhone: &p})
	if err != nil || loc.Profile.Description != "Cosy" {
		t.Fatalf("%v %+v", err, loc)
	}
	long := strings.Repeat("a", 751)
	if _, err := c.UpdateLocation(context.Background(), tenantA.String(), LocationUpdate{Description: &long}); err == nil {
		t.Fatal("description over 750 refused")
	}
}

func TestReplyStaysOnTheLocation(t *testing.T) {
	c, done := fakeGoogle(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v4/accounts/1/locations/9/reviews/r1/reply" {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
	})
	defer done()
	ctx := context.Background()
	if err := c.ReplyTo(ctx, tenantA.String(), "r1", "Thank you"); err != nil {
		t.Fatal(err)
	}
	if err := c.ReplyTo(ctx, tenantA.String(), "accounts/2/locations/5/reviews/r1", "x"); err == nil {
		t.Fatal("a review of another location is refused")
	}
}

func TestPerformanceShape(t *testing.T) {
	c, done := fakeGoogle(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/perf/locations/9:fetchMultiDailyMetricsTimeSeries") {
			t.Errorf("path %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"multiDailyMetricTimeSeries":[{"dailyMetricTimeSeries":[{"dailyMetric":"CALL_CLICKS","timeSeries":{"datedValues":[{"date":{"year":2026,"month":12,"day":1},"value":"4"}]}}]}]}`)
	})
	defer done()
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p, err := c.Performance(context.Background(), tenantA.String(), from, from.AddDate(0, 0, 6))
	if err != nil || p.From != "2026-12-01" || len(p.Metrics["CALL_CLICKS"]) != 1 || p.Metrics["CALL_CLICKS"][0].Value != 4 {
		t.Fatalf("%v %+v", err, p)
	}
}

func TestReviewLinks(t *testing.T) {
	pid := "ChIJN1t_tDeuEmsRUsoyG83frY4"
	if got := ReviewURLFor(pid, ""); got != "https://search.google.com/local/writereview?placeid="+pid {
		t.Fatal(got)
	}
	if got := ReviewURLFor("", "https://g.page/r/abc/review"); got != "https://g.page/r/abc/review" {
		t.Fatal(got)
	}
	if NormalizeReviewLink("https://evil.example/review") != "" || NormalizeReviewLink("javascript:alert(1)") != "" {
		t.Fatal("only Google hosts")
	}
	if NormalizeReviewLink("maps.google.com/?place_id="+pid) != WriteReviewURL(pid) {
		t.Fatal("place id link rewritten")
	}
}

func TestSSOLinkPush(t *testing.T) {
	var calls atomic.Int32
	status := http.StatusBadGateway
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/s2s/the-nook/google-review" || r.Header.Get("X-API-Key") != "k" || in["url"] == "" {
			t.Errorf("request %s %s %v", r.Method, r.URL, in)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	l := SSOLink{AuthURL: srv.URL, Key: "k"}
	if err := l.Push(context.Background(), "the-nook", "https://g.page/r/x"); err == nil || calls.Load() != 3 {
		t.Fatalf("5xx is tried 3 times then gives up: %v %d", err, calls.Load())
	}
	status = http.StatusBadRequest
	calls.Store(0)
	if err := l.Push(context.Background(), "the-nook", "https://g.page/r/x"); err == nil || calls.Load() != 1 {
		t.Fatalf("4xx is final: %v %d", err, calls.Load())
	}
}

func TestNotificationIsReview(t *testing.T) {
	n := Notification{Type: "NEW_REVIEW", Location: "accounts/1/locations/9", Review: "accounts/1/locations/9/reviews/r1"}
	if !n.IsReview() {
		t.Fatal("review on its location")
	}
	n.Review = "accounts/1/locations/8/reviews/r1"
	if n.IsReview() {
		t.Fatal("review of another location")
	}
	if (Notification{Type: "GOOGLE_UPDATE", Location: "accounts/1/locations/9"}).IsReview() {
		t.Fatal("other types are dropped")
	}
}
