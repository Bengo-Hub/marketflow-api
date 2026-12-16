package presence

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

func TestHolidays(t *testing.T) {
	if e := easter(2027).Format(time.DateOnly); e != "2027-03-28" {
		t.Fatalf("easter 2027 = %s", e)
	}
	got := UpcomingHolidays("Kenya", time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC), 30)
	var dates []string
	for _, h := range got {
		dates = append(dates, h.Date)
	}
	if !slices.Equal(dates, []string{"2026-12-25", "2026-12-26", "2027-01-01"}) {
		t.Fatalf("holidays = %v", got)
	}
	if len(UpcomingHolidays("UG", time.Now(), 365)) != 0 {
		t.Fatal("a country without a list gets none")
	}
}

func TestServiceName(t *testing.T) {
	for in, want := range map[string]string{
		"School fees system - KES 5,000 a month": "School fees system", "Birthday cakes (from Ksh 1,500)": "Birthday cakes",
		"Bread": "Bread", "ab": "", "": "",
	} {
		if got := serviceName(in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

// fakeGoogle is a verified profile that keeps what it is sent.
type fakeGoogle struct {
	loc     gbp.Location
	posts   []gbp.Post
	special []gbp.SpecialDay
	added   [][]gbp.ServiceInput
	now     time.Time
}

func (f *fakeGoogle) Location(context.Context, string) (gbp.Location, error) { return f.loc, nil }
func (f *fakeGoogle) PhotoCount(context.Context, string) (int, error)        { return 1, nil }
func (f *fakeGoogle) Posts(context.Context, string, string) (gbp.PostPage, error) {
	return gbp.PostPage{LocalPosts: f.posts}, nil
}
func (f *fakeGoogle) Keywords(context.Context, string, time.Time, time.Time, string) (gbp.KeywordPage, error) {
	return gbp.KeywordPage{Keywords: []gbp.Keyword{{Keyword: "bread", Value: 3}, {Keyword: "bakery busia", Value: 90}}}, nil
}
func (f *fakeGoogle) CreatePost(_ context.Context, _ string, in gbp.PostInput) (gbp.Post, error) {
	p := gbp.Post{Name: "x/1", Summary: in.Summary, State: "LIVE", CreateTime: f.now.Format(time.RFC3339)}
	f.posts = append(f.posts, p)
	return p, nil
}
func (f *fakeGoogle) UpdateLocation(_ context.Context, _ string, in gbp.LocationUpdate) (gbp.Location, error) {
	f.special = append(f.special, in.SpecialHours...)
	if len(in.Services) > 0 {
		f.added = append(f.added, in.Services)
	}
	for _, s := range in.Services {
		b, _ := json.Marshal(map[string]any{"freeFormServiceItem": map[string]any{"label": map[string]any{"displayName": s.Name}}})
		var it gbp.ServiceItem
		_ = json.Unmarshal(b, &it)
		f.loc.ServiceItems = append(f.loc.ServiceItems, it)
	}
	return f.loc, nil
}

func item(o Optimisation, key string) HealthItem {
	for _, i := range o.Items {
		if i.Key == key {
			return i
		}
	}
	return HealthItem{}
}

func TestOptimise(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	tid := seed(t, db)
	now := time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC)
	var asked []map[string]string
	writer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Field string            `json:"field"`
			Form  map[string]string `json:"form"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		in.Form["field"] = in.Field
		asked = append(asked, in.Form)
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "Fresh bread every morning in Busia."})
	}))
	defer writer.Close()
	g := &fakeGoogle{now: now}
	g.loc.Metadata.HasVoiceOfMerchant, g.loc.Metadata.CanModifyServiceList = true, true
	s := &Service{DB: db, Google: g, Writer: &fieldsuggest.Client{URL: writer.URL}, Sleep: func(context.Context, time.Duration) {},
		Now:      func() time.Time { return now },
		Identity: func(context.Context, *ent.Tenant) (Identity, error) { return Identity{Name: "Loaf", Country: "KE"}, nil },
		Offers:   func(context.Context, uuid.UUID) []string { return []string{"Bread - KES 60", "Birthday cakes"} },
		Gate:     func(context.Context, uuid.UUID, string) bool { return true }}

	// Nothing allowed: a score and advice, and no change at Google.
	o, err := s.Optimise(ctx, tid, Allowed{})
	if err != nil || len(g.added) != 0 || len(g.posts) != 0 {
		t.Fatalf("a check changes nothing: %v %v %v", err, g.added, g.posts)
	}
	if !slices.Equal(o.NewServices, []string{"Bread", "Birthday cakes"}) || item(o, "services").Done || item(o, "holidays").Done || item(o, "verified").Advice != "" {
		t.Fatalf("advice = %+v", o)
	}

	// Allowed: the offers become services and one update goes out, with the real search terms.
	o, err = s.Optimise(ctx, tid, Allowed{Sync: true, Post: true})
	if err != nil || o.Error != "" || o.LastPostError != "" || len(g.added) != 1 || len(g.posts) != 1 || !item(o, "services").Done || !item(o, "posts").Done {
		t.Fatalf("allowed: %+v %v", o, err)
	}
	if f := asked[len(asked)-1]; f["field"] != "gbp_update" || f["search_terms"] != "bakery busia, bread" || f["offer"] == "" || f["holiday"] == "" {
		t.Fatalf("the writer was given %v", f)
	}

	// The owner removes a service at Google: it is not put back, and no second post this week.
	g.loc.ServiceItems = g.loc.ServiceItems[:1]
	if _, err = s.Optimise(ctx, tid, Allowed{Sync: true, Post: true}); err != nil || len(g.added) != 1 || len(g.posts) != 1 {
		t.Fatalf("again: %v added %v posts %d", err, g.added, len(g.posts))
	}

	// Holidays wait for a person: the usual hours change nothing, closed goes to the profile.
	if _, err = s.SetHoliday(ctx, tid, "2026-12-26", HolidayUsual, "", ""); err != nil || len(g.special) != 0 {
		t.Fatalf("usual hours: %v %v", err, g.special)
	}
	if _, err = s.SetHoliday(ctx, tid, "2026-12-25", HolidayClosed, "", ""); err != nil || len(g.special) != 1 || !g.special[0].Closed {
		t.Fatalf("closed: %v %v", err, g.special)
	}
	o, err = s.SetHoliday(ctx, tid, "2027-01-01", HolidayHours, "10:00", "14:00")
	if err != nil || !item(o, "holidays").Done {
		t.Fatalf("holidays decided: %+v %v", o.Holidays, err)
	}
	for _, bad := range [][4]string{{"2027-06-01", HolidayClosed}, {"2026-12-25", "maybe"}, {"2026-12-25", HolidayHours}} {
		if _, err := s.SetHoliday(ctx, tid, bad[0], bad[1], bad[2], bad[3]); err != ErrHoliday {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// fakeRemote is a Business Profile for the drift check.
type fakeRemote struct{ fakePage }

// Google's API policy: the job never undoes a change made on the Business Profile itself, and a
// person still can.
func TestAutosyncLeavesGoogleChanges(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	tid := seed(t, db)
	prof := &fakeRemote{fakePage{have: map[string]string{"description": "old"}}}
	s := &Service{DB: db, GBP: prof, Sleep: func(context.Context, time.Duration) {},
		Identity: func(context.Context, *ent.Tenant) (Identity, error) { return Identity{Name: "Loaf"}, nil },
		Gate:     func(context.Context, uuid.UUID, string) bool { return true }}
	if err := svcconfig.SetTenant(ctx, db, tid, KeyAutosync, "on", "test"); err != nil {
		t.Fatal(err)
	}
	j := &Job{Svc: s, Logger: zap.NewNop()}
	if _, pushed, _ := j.RunOnce(ctx); pushed != 1 || prof.have["description"] == "old" {
		t.Fatalf("the first push: %d %v", pushed, prof.have)
	}
	prof.have["description"] = "changed by Google"
	if _, pushed, _ := j.RunOnce(ctx); pushed != 0 || prof.have["description"] != "changed by Google" {
		t.Fatalf("a change made there was undone: %d %v", pushed, prof.have)
	}
	rec, err := s.Push(ctx, tid, BusinessProfile, []string{"description"}, "user:1")
	if err != nil || !rec.Push.Confirmed || prof.have["description"] == "changed by Google" {
		t.Fatalf("a person may push it: %+v %v", rec, err)
	}
	// A new approved text is ours to send.
	prof.have["description"] = "changed by Google"
	b := ReadBios(db.Tenant.GetX(ctx, tid))
	_ = b.Approve(Long, "We bake twice a day now.", "u", time.Now())
	if err := saveBios(ctx, db, tid, b); err != nil {
		t.Fatal(err)
	}
	if _, pushed, _ := j.RunOnce(ctx); pushed != 1 {
		t.Fatal("a new approved value is pushed")
	}
}
