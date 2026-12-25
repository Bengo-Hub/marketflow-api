package customerrecap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/signedlink"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

// testLinks signs and opens at a fixed time in the 2026 season, so the tests outlive the links.
func testLinks(key []byte) *signedlink.Signer {
	return NewLinks(key).WithClock(func() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) })
}

func part(src string, contactID uuid.UUID, final bool) recap.Recap {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return recap.Recap{Contract: recap.ContractVersion, Scope: recap.ScopeCustomer, SubjectID: contactID.String(),
		Year: 2026, Label: "Year in Review", PeriodFrom: from, PeriodTo: from.AddDate(1, 0, 0),
		CoveredTo: from.AddDate(0, 11, 24), Final: final, Sources: []string{src},
		Cards: []recap.Card{{Kind: recap.KindStat, Key: src + "_visits", Source: src, Title: "Visits", Value: 4, Display: "4"}}}
}

// source serves the customer route: a recap for the contacts in with, 204 for the rest.
func source(t *testing.T, name string, with map[uuid.UUID]bool, final bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "svc" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/s2s/recap/customer") || r.URL.Query().Get("year") != "2026" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		id, _ := uuid.Parse(r.URL.Query().Get("crm_contact_id"))
		if !with[id] {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(part(name, id, final))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func status(t *testing.T, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
	t.Cleanup(srv.Close)
	return srv
}

func TestLinkRoundTrip(t *testing.T) {
	s := &Service{Links: testLinks(testKey), PortalURL: "https://marketflow.example/"}
	id := uuid.New()
	tok, err := s.Token(id, 2026)
	if err != nil {
		t.Fatal(err)
	}
	gotID, gotYear, err := s.open(tok)
	if err != nil || gotID != id || gotYear != 2026 {
		t.Fatalf("open = %v %d %v, want %v 2026", gotID, gotYear, err, id)
	}
	u, _ := s.URL(id, 2026)
	if u != "https://marketflow.example/r/"+tok {
		t.Errorf("URL = %q", u)
	}
	// Another key does not open it, and neither does a changed token.
	other := &Service{Links: testLinks([]byte("another key that is long enough!"))}
	if _, _, err := other.open(tok); !errors.Is(err, ErrLink) {
		t.Errorf("other key opened the link: %v", err)
	}
	flip := byte('A')
	if tok[5] == 'A' {
		flip = 'B'
	}
	if _, _, err := s.open(tok[:5] + string(flip) + tok[6:]); !errors.Is(err, ErrLink) {
		t.Errorf("tampered link opened: %v", err)
	}
	none := &Service{}
	if _, err := none.Token(id, 2026); !errors.Is(err, ErrNoLinks) {
		t.Errorf("Token without a key = %v", err)
	}
	if _, _, err := none.open(tok); !errors.Is(err, ErrLink) {
		t.Errorf("open without a key = %v", err)
	}
}

func TestLinkExpiresAfterTheSeason(t *testing.T) {
	if got := linkExpiry(2026); !got.Equal(time.Date(2027, time.April, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("linkExpiry(2026) = %v", got)
	}
}

func TestComposeMergesSources(t *testing.T) {
	id := uuid.New()
	pos := source(t, "pos", map[uuid.UUID]bool{id: true}, true)
	ord := source(t, "ordering", map[uuid.UUID]bool{id: true}, false)
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}, {"ordering", ord.URL}, {"logistics", ""}}}
	r, ttl, err := s.compose(context.Background(), uuid.New(), id, 2026)
	if err != nil {
		t.Fatal(err)
	}
	if r == nil || len(r.Cards) != 2 || r.Final {
		t.Fatalf("merged = %+v", r)
	}
	if ttl != time.Hour {
		t.Errorf("a running year is kept %v, want 1h", ttl)
	}
	if len(r.Missing) != 1 || r.Missing[0].Source != "logistics" {
		t.Errorf("missing = %+v", r.Missing)
	}
}

func TestComposeFinalYearKeptADay(t *testing.T) {
	id := uuid.New()
	pos := source(t, "pos", map[uuid.UUID]bool{id: true}, true)
	old := status(t, http.StatusNotFound) // an older deploy without the route
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}, {"ordering", old.URL}}}
	r, ttl, err := s.compose(context.Background(), uuid.New(), id, 2026)
	if err != nil || r == nil || !r.Final {
		t.Fatalf("compose = %+v, %v", r, err)
	}
	if ttl != 24*time.Hour {
		t.Errorf("a final year is kept %v, want 24h", ttl)
	}
}

func TestComposeNobody(t *testing.T) {
	pos := source(t, "pos", nil, true)
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}}}
	r, err := s.Compose(context.Background(), uuid.New(), uuid.New(), 2026)
	if err != nil || r != nil {
		t.Fatalf("Compose = %+v, %v; want nil, nil", r, err)
	}
}

func TestComposeFailsWhenASourceFails(t *testing.T) {
	id := uuid.New()
	pos := source(t, "pos", map[uuid.UUID]bool{id: true}, true)
	bad := status(t, http.StatusInternalServerError)
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}, {"ordering", bad.URL}}}
	if _, err := s.Compose(context.Background(), uuid.New(), id, 2026); err == nil {
		t.Fatal("a failed source must fail the recap, so no customer gets half a year")
	}
}

func TestReachDecorator(t *testing.T) {
	with, without := uuid.New(), uuid.New()
	pos := source(t, "pos", map[uuid.UUID]bool{with: true}, true)
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}}, Links: testLinks(testKey),
		PortalURL: "https://marketflow.example"}
	dec := s.ReachDecorator()
	rows := []*ent.Contact{{ID: without}, {ID: with}}

	// Without recap_year the reach is left alone.
	if got, err := dec(context.Background(), uuid.New(), url.Values{}, rows); err != nil || got != nil {
		t.Fatalf("no recap_year: %+v, %v", got, err)
	}

	got, err := dec(context.Background(), uuid.New(), url.Values{"recap_year": {"2026"}}, rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Keep) != 1 || got.Keep[0].ID != with {
		t.Fatalf("keep = %+v", got.Keep)
	}
	link, _ := got.Extra[with]["link"].(string)
	if !strings.HasPrefix(link, "https://marketflow.example/r/") {
		t.Errorf("link = %q", link)
	}
	if id, year, err := s.open(strings.TrimPrefix(link, "https://marketflow.example/r/")); err != nil || id != with || year != 2026 {
		t.Errorf("the link opens %v %d %v", id, year, err)
	}
	if got.Flags["recap_filter"] != true {
		t.Errorf("flags = %+v", got.Flags)
	}

	// An empty page still says the list was narrowed, or notifications-api refuses the broadcast.
	empty, err := dec(context.Background(), uuid.New(), url.Values{"recap_year": {"2026"}}, nil)
	if err != nil || empty == nil || empty.Flags["recap_filter"] != true {
		t.Fatalf("empty page: %+v, %v", empty, err)
	}

	if _, err := dec(context.Background(), uuid.New(), url.Values{"recap_year": {"twenty"}}, rows); err == nil {
		t.Error("a bad recap_year must fail")
	}
	bad := status(t, http.StatusBadGateway)
	failing := &Service{ServiceKey: "svc", Sources: []Source{{"pos", bad.URL}}, Links: testLinks(testKey)}
	if _, err := failing.ReachDecorator()(context.Background(), uuid.New(), url.Values{"recap_year": {"2026"}}, rows); err == nil {
		t.Error("a failed source must fail the page so the engine tries it again")
	}
	noKey := &Service{Sources: []Source{{"pos", pos.URL}}}
	if _, err := noKey.ReachDecorator()(context.Background(), uuid.New(), url.Values{"recap_year": {"2026"}}, rows); !errors.Is(err, ErrNoLinks) {
		t.Errorf("no key = %v", err)
	}
}

func TestHexColour(t *testing.T) {
	for in, want := range map[string]bool{"#fff": true, "#0a7cFF": true, "fff": false, "#ggg": false, "#12345": false, "": false} {
		if got := hexColour(in); got != want {
			t.Errorf("hexColour(%q) = %v", in, got)
		}
	}
}
