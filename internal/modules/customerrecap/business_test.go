package customerrecap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
)

func businessPart(src string, final bool) recap.Recap {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return recap.Recap{Contract: recap.ContractVersion, Scope: recap.ScopeBusiness,
		Year: 2026, Label: "Year in Review", PeriodFrom: from, PeriodTo: from.AddDate(1, 0, 0),
		CoveredTo: from.AddDate(0, 11, 24), Final: final, Sources: []string{src},
		Cards: []recap.Card{{Kind: recap.KindStat, Key: src + "_revenue", Source: src, Title: "Revenue", Value: 1200, Display: "KES 1,200"}}}
}

// businessSource serves the business route for 2026 and nothing else.
func businessSource(t *testing.T, name string, final bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "svc" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/s2s/recap/business") || r.URL.Query().Get("year") != "2026" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(businessPart(name, final))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBusinessMergesSources(t *testing.T) {
	pos := businessSource(t, "pos", true)
	ord := businessSource(t, "ordering", false)
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}, {"ordering", ord.URL}, {"logistics", ""}}}
	r, ttl, err := s.composeBusiness(context.Background(), uuid.New(), 2026)
	if err != nil {
		t.Fatal(err)
	}
	if r == nil || len(r.Cards) != 2 || r.Final || r.Scope != recap.ScopeBusiness {
		t.Fatalf("merged = %+v", r)
	}
	if ttl != businessTTL {
		t.Errorf("a running year is kept %v, want %v", ttl, businessTTL)
	}
	if len(r.Missing) != 1 || r.Missing[0].Source != "logistics" {
		t.Errorf("a source without the route is named: missing = %+v", r.Missing)
	}
}

func TestBusinessFinalYearKeptADay(t *testing.T) {
	pos := businessSource(t, "pos", true)
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}}}
	r, ttl, err := s.composeBusiness(context.Background(), uuid.New(), 2026)
	if err != nil || r == nil || !r.Final {
		t.Fatalf("r = %+v, err = %v", r, err)
	}
	if ttl != businessFinalTTL {
		t.Errorf("a finished year is kept %v, want %v", ttl, businessFinalTTL)
	}
}

// A source that fails is named and the page still shows, but that answer is not kept.
func TestBusinessShowsTheRestWhenASourceFails(t *testing.T) {
	pos := businessSource(t, "pos", true)
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", pos.URL}, {"ordering", status(t, http.StatusServiceUnavailable).URL}}}
	r, ttl, err := s.composeBusiness(context.Background(), uuid.New(), 2026)
	if err != nil {
		t.Fatal(err)
	}
	if r == nil || len(r.Cards) != 1 || len(r.Missing) != 1 || r.Missing[0].Source != "ordering" {
		t.Fatalf("r = %+v", r)
	}
	if ttl != 0 {
		t.Errorf("a partial answer is kept %v, want not kept", ttl)
	}
}

func TestBusinessFailsWhenNoSourceAnswers(t *testing.T) {
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", status(t, http.StatusInternalServerError).URL}}}
	if _, _, err := s.composeBusiness(context.Background(), uuid.New(), 2026); err == nil {
		t.Fatal("no source answered, want an error")
	}
}

func TestBusinessNothingYet(t *testing.T) {
	s := &Service{ServiceKey: "svc", Sources: []Source{{"pos", status(t, http.StatusNoContent).URL}}}
	r, _, err := s.composeBusiness(context.Background(), uuid.New(), 2026)
	if err != nil || r != nil {
		t.Fatalf("r = %+v, err = %v; want nil, nil", r, err)
	}
}
