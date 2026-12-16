package seo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// Terms seen often and clicked rarely become themes; the business's own name, a clicked term and
// a rare one do not.
func TestSuggestThemes(t *testing.T) {
	s := &SearchTermsSummary{Terms: []SearchTerm{
		{Query: "aloe vera gel nairobi", Impressions: 300, Clicks: 1, CTR: 1.0 / 300},
		{Query: "Hadia Africa shop", Impressions: 500, Clicks: 1, CTR: 0.002},
		{Query: "skin care routine", Impressions: 100, Clicks: 20, CTR: 0.2},
		{Query: "body lotion", Impressions: 5, CTR: 0},
		{Query: "best body lotion", Impressions: 200, CTR: 0},
		{Query: "shea butter kenya", Impressions: 900, Clicks: 2, CTR: 2.0 / 900},
	}}
	got := SuggestThemes(s, "Hadia Africa", 20, 0.02, 15)
	if len(got) != 2 || got[0].Phrase != "shea butter kenya" || got[1].Phrase != "aloe vera gel nairobi" {
		t.Fatalf("%+v", got)
	}
	if len(SuggestThemes(nil, "x", 20, 0.02, 15)) != 0 {
		t.Fatal("no summary, no themes")
	}
}

func TestTotals(t *testing.T) {
	p := gbp.Performance{Metrics: map[string][]gbp.DayValue{"CALL_CLICKS": {{Value: 2}, {Value: 3}}, "WEBSITE_CLICKS": nil}}
	got := Totals(p)
	if got["CALL_CLICKS"] != 5 || got["WEBSITE_CLICKS"] != 0 {
		t.Fatalf("%v", got)
	}
}

type fakeGBP struct {
	status   gbp.Status
	err      error
	calls    atomic.Int32
	reviews  []gbp.Review
	replied  map[string]string
	replyErr error
	total    int
}

func (f *fakeGBP) Status(ctx context.Context, tenant string) (gbp.Status, error) {
	f.calls.Add(1)
	return f.status, f.err
}
func (f *fakeGBP) Reviews(ctx context.Context, tenant string, since time.Time, token string) (gbp.ReviewPage, error) {
	if f.err != nil {
		return gbp.ReviewPage{}, f.err
	}
	return gbp.ReviewPage{Reviews: f.reviews, Total: f.total}, nil
}
func (f *fakeGBP) ReplyTo(ctx context.Context, tenant, id, comment string) error {
	if f.replyErr != nil {
		return f.replyErr
	}
	if f.replied == nil {
		f.replied = map[string]string{}
	}
	f.replied[id] = comment
	return nil
}
func (f *fakeGBP) Performance(ctx context.Context, tenant string, from, to time.Time, m ...string) (gbp.Performance, error) {
	return gbp.Performance{}, f.err
}
func (f *fakeGBP) Keywords(ctx context.Context, tenant string, from, to time.Time, token string) (gbp.KeywordPage, error) {
	return gbp.KeywordPage{}, f.err
}

// gbp_not_approved reads as waiting for Google, once (never retried); a missing connection and an
// outage have their own states.
func TestReadProfileStates(t *testing.T) {
	tid := uuid.New()
	cases := []struct {
		f    *fakeGBP
		want string
	}{
		{&fakeGBP{err: &gbp.Error{HTTPStatus: 503, Code: "gbp_not_approved"}}, ProfileWaitingGoogle},
		{&fakeGBP{err: &gbp.Error{HTTPStatus: 409, Code: "not_connected"}}, ProfileNotConnected},
		{&fakeGBP{status: gbp.Status{Connected: false}}, ProfileNotConnected},
		{&fakeGBP{err: errors.New("dial tcp: refused")}, ProfileUnavailable},
		{&fakeGBP{status: gbp.Status{Connected: true, LocationName: "Hadia", LocationID: "accounts/1/locations/2"}}, ProfileConnected},
	}
	for _, c := range cases {
		ps, _ := readProfile(context.Background(), c.f, tid)
		if ps.State != c.want || c.f.calls.Load() != 1 {
			t.Fatalf("%v: state %s after %d calls", c.f.err, ps.State, c.f.calls.Load())
		}
	}
	if ps, _ := readProfile(context.Background(), nil, tid); ps.State != ProfileUnavailable {
		t.Fatal("no client")
	}
}

// A busy writer is tried again; after draftAttempts it gives up, and a refusal is final at once.
func TestAIDrafterRetryAndGiveUp(t *testing.T) {
	draftBase = time.Millisecond
	var n atomic.Int32
	answer := func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"field":"review_reply","text":"Asante sana Amina!"}`))
	}
	srv := httptest.NewServer(http.HandlerFunc(answer))
	got, err := AIDrafter{URL: srv.URL, Key: "k"}.Draft(context.Background(), uuid.New(), gbp.Review{Stars: 5, Text: "Huduma nzuri", AuthorName: "Amina W"})
	srv.Close()
	if err != nil || got != "Asante sana Amina!" || n.Load() != 2 {
		t.Fatalf("%q %v after %d", got, err, n.Load())
	}
	for status, want := range map[int]int32{http.StatusServiceUnavailable: draftAttempts, http.StatusUnprocessableEntity: 1} {
		n.Store(0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.WriteHeader(status)
		}))
		_, err := AIDrafter{URL: srv.URL}.Draft(context.Background(), uuid.New(), gbp.Review{Stars: 1})
		srv.Close()
		if err == nil || n.Load() != want {
			t.Fatalf("%d: %v after %d", status, err, n.Load())
		}
	}
}

func TestStarsAndFingerprint(t *testing.T) {
	if stars(4) != "★★★★☆" || stars(9) != "★★★★★" || stars(0) != "★☆☆☆☆" {
		t.Fatal("stars")
	}
	if ReviewFingerprint("a") == ReviewFingerprint("b") || len(ReviewFingerprint("a")) != 64 {
		t.Fatal("fingerprint")
	}
}
