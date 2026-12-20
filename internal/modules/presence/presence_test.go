package presence

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
)

func week() sharedcache.OpeningHours {
	return sharedcache.OpeningHours{
		"monday":   {{Open: 8 * 60, Close: 13 * 60}, {Open: 14 * 60, Close: 17 * 60}},
		"friday":   {{Open: 18 * 60, Close: 2 * 60}}, // past midnight
		"saturday": {{Open: 9 * 60, Close: 24 * 60}},
	}
}

func TestHoursRoundTrip(t *testing.T) {
	h := week()
	want := HoursText(h)
	if !strings.HasPrefix(want, "mon 08:00-13:00, 14:00-17:00; tue closed") || !strings.Contains(want, "sat 09:00-24:00") {
		t.Fatalf("canonical %q", want)
	}
	if got := FacebookHoursText(FacebookHours(h)); got != want {
		t.Errorf("facebook round trip %q, want %q", got, want)
	}
	ps := GooglePeriods(h)
	if got := GoogleHoursText(ps); got != want {
		t.Errorf("google round trip %q, want %q", got, want)
	}
	for _, p := range ps {
		if p.OpenDay == "FRIDAY" && p.CloseDay != "SATURDAY" {
			t.Errorf("an overnight range closes the next day: %+v", p)
		}
	}
	if HoursText(nil) != "" || FacebookHoursText(nil) != "" || GoogleHoursText(nil) != "" {
		t.Error("no hours must be empty, never all closed")
	}
}

func profile(t *testing.T) Profile {
	t.Helper()
	bios := ReadBios(&ent.Tenant{Metadata: map[string]any{}})
	now := time.Now()
	for l, text := range map[string]string{Short: "Fresh bread in Busia", Medium: "Fresh bread and cakes baked daily in Busia.", Long: "We bake every morning."} {
		if err := bios.Approve(l, text, "user:1", now); err != nil {
			t.Fatal(err)
		}
	}
	id := Identity{Name: "Loaf", Phone: "+254 712 345 678", Website: "https://loaf.example.com/", Hours: week(), UseCases: []string{"bakery", "coffee_shop"}}
	return Build(&ent.Tenant{Slug: "loaf"}, id, "warm", actionlink.Candidates{Website: id.Website, Booking: "https://app.example.com/book/loaf"}, bios)
}

func TestBuildSaysWhereEachValueComesFrom(t *testing.T) {
	p := profile(t)
	if p.Name.Source != SourceAuth || p.Voice.Source != SourceMarketFlow || p.MainLink.Source != SourceResolver {
		t.Fatalf("sources %+v %+v %+v", p.Name, p.Voice, p.MainLink)
	}
	if p.MainLink.Kind != actionlink.KindWebsite || p.Booking.Kind != actionlink.KindBooking {
		t.Fatalf("links %+v %+v", p.MainLink, p.Booking)
	}
	if len(p.Categories) != 2 || p.Categories[1] != "coffee shop" {
		t.Fatalf("categories %v", p.Categories)
	}
}

func TestWantAndDifferences(t *testing.T) {
	p := profile(t)
	want := Want(Facebook, p)
	if want.Values["about"] != "Fresh bread in Busia" || want.Raw["phone"] != "+254 712 345 678" || want.Values["hours"] == "" {
		t.Fatalf("want %+v", want)
	}
	have := map[string]string{"about": Normal("about", "Fresh  bread in Busia "), "description": "old", "website": "https://loaf.example.com",
		"phone": "0712345678", "hours": want.Values["hours"]}
	diffs := Differences(want, have)
	if len(diffs) != 1 || diffs[0].Field != "description" || diffs[0].Ours != "We bake every morning." {
		t.Fatalf("diffs %+v", diffs)
	}
	// A field the profile has no value for is never pushed or listed.
	p.Bios = ReadBios(&ent.Tenant{Metadata: map[string]any{}})
	if _, ok := Want(Facebook, p).Values["about"]; ok {
		t.Fatal("an empty bio would blank the Page's description")
	}
	if got := Want(YouTube, profile(t)).Values["keywords"]; got != `bakery "coffee shop"` {
		t.Fatalf("keywords %q", got)
	}
	if _, ok := CapabilityOf(Instagram); !ok || Want(Instagram, profile(t)).Raw["bio"] == "" {
		t.Fatal("the Instagram guide has no text to paste")
	}
}

func TestBiosApprove(t *testing.T) {
	b := ReadBios(&ent.Tenant{Metadata: map[string]any{}})
	if err := b.Approve(Short, strings.Repeat("a", 81), "u", time.Now()); !errors.Is(err, ErrTooLong) {
		t.Fatalf("too long: %v", err)
	}
	if err := b.Approve("huge", "x", "u", time.Now()); !errors.Is(err, ErrLength) {
		t.Fatalf("length: %v", err)
	}
	for i := 1; i <= 5; i++ {
		b[Short].Draft = "draft"
		if err := b.Approve(Short, "  text   "+string(rune('a'+i)), "u", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	x := b[Short]
	if x.Approved.Version != 5 || x.Approved.Text != "text f" || len(x.History) != keepApproved || x.Draft != "" {
		t.Fatalf("%+v", x)
	}
	// Stored and read back from tenant metadata.
	raw, _ := json.Marshal(b)
	var md map[string]any
	_ = json.Unmarshal(raw, &md)
	back := ReadBios(&ent.Tenant{Metadata: map[string]any{MetaBios: md}})
	if back.Text(Short) != "text f" || back[Short].Approved.Version != 5 || len(back[Short].History) != keepApproved {
		t.Fatalf("read back %+v", back[Short])
	}
}

func TestRetryGivesUp(t *testing.T) {
	var waits []time.Duration
	sleep := func(_ context.Context, d time.Duration) { waits = append(waits, d) }
	calls := 0
	err := withRetry(context.Background(), sleep, func() error { calls++; return &ProfileError{Msg: "connection refused"} })
	if err == nil || calls != retryAttempts || len(waits) != retryAttempts-1 {
		t.Fatalf("network failure: calls %d waits %v err %v", calls, waits, err)
	}
	for _, final := range []error{&ProfileError{Status: 503, Code: CodeNotApproved}, &ProfileError{Status: 502, Code: "google_error"},
		&ProfileError{Status: 409, Code: "not_connected"}, errors.New("bad value")} {
		calls = 0
		if err := withRetry(context.Background(), sleep, func() error { calls++; return final }); err == nil || calls != 1 {
			t.Fatalf("%v was tried %d times", final, calls)
		}
	}
	calls = 0
	if err := withRetry(context.Background(), sleep, func() error {
		calls++
		if calls < 2 {
			return &ProfileError{Status: 504} // a proxy timeout
		}
		return nil
	}); err != nil || calls != 2 {
		t.Fatalf("a recovered call: %d %v", calls, err)
	}
}

// gbpConns is a connected tenant for the shared client.
type gbpConns struct{ conn *gbp.Connection }

func (gbpConns) Configured(context.Context) bool { return true }
func (f gbpConns) Find(context.Context, uuid.UUID) (*gbp.Connection, error) {
	return f.conn, nil
}
func (gbpConns) AccessToken(context.Context, *gbp.Connection) (string, error) { return "tok", nil }

func TestSharedGBP(t *testing.T) {
	tid := uuid.New()
	var body map[string]any
	approved := true
	var refused atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/locations/9" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("%s auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if !approved {
			refused.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"My Business API has not been used in project 1","status":"PERMISSION_DENIED"}}`))
			return
		}
		if r.Method == http.MethodPatch {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		_, _ = w.Write([]byte(`{"profile":{"description":"We bake"},"phoneNumbers":{"primaryPhone":"+254 712 345 678"},` +
			`"websiteUri":"https://loaf.example.com/","regularHours":{"periods":[{"openDay":"MONDAY","openTime":{"hours":8},"closeDay":"MONDAY","closeTime":{"hours":17}}]}}`))
	}))
	defer srv.Close()
	conns := gbpConns{conn: &gbp.Connection{TenantID: tid, Account: "accounts/1", Location: "accounts/1/locations/9"}}
	g := &GBPRemote{Client: SharedGBP{C: gbp.Client{API: gbp.API{Hosts: gbp.Hosts{BusinessInfo: srv.URL}}, Conns: conns}}}
	have, err := g.Read(context.Background(), tid, Target{})
	if err != nil || have["website"] != "https://loaf.example.com" || have["phone"] != "254712345678" || !strings.HasPrefix(have["hours"], "mon 08:00-17:00") {
		t.Fatalf("%v %v", have, err)
	}
	want := Desired{Raw: map[string]string{"description": "Fresh bread", "phone": "+254 712 345 678", "hours": HoursText(week())}, Hours: week()}
	if err := g.Write(context.Background(), tid, Target{}, want, []string{"description", "hours"}); err != nil {
		t.Fatal(err)
	}
	profile, _ := body["profile"].(map[string]any)
	hours, _ := body["regularHours"].(map[string]any)
	if profile["description"] != "Fresh bread" || body["phoneNumbers"] != nil || hours == nil || len(hours["periods"].([]any)) != 4 {
		t.Fatalf("patch body %v", body)
	}
	approved = false
	_, err = g.Read(context.Background(), tid, Target{})
	if !notApproved(err) || retryable(err) || !strings.Contains(plainError(err), "waiting for Google") {
		t.Fatalf("not approved: %v", err)
	}
	// The shared client must not send a not-approved read again either.
	if n := refused.Load(); n != 1 {
		t.Fatalf("not approved was asked %d times, want 1", n)
	}
}
