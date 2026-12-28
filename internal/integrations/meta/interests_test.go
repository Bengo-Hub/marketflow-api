package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSearchInterests(t *testing.T) {
	var kind, q, limit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind, q, limit = r.URL.Query().Get("type"), r.URL.Query().Get("q"), r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"data":[{"id":"6003","name":"Skin care (cosmetics)","path":["Interests","Beauty"]}]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	list, err := c.SearchInterests(context.Background(), "tok", " Skin care ", 5)
	if err != nil || len(list) != 1 || list[0].ID != "6003" || list[0].PlainName() != "Skin care" || kind != "adinterest" || q != "Skin care" || limit != "5" {
		t.Fatalf("list %+v err %v type %q q %q limit %q", list, err, kind, q, limit)
	}
	if _, err := c.SearchInterests(context.Background(), "tok", " ", 5); err == nil {
		t.Fatal("an empty word asks nothing")
	}
}

// Interests travel only with Advantage+ audience on, where they are a starting point.
func TestAdSetInterests(t *testing.T) {
	var targeting map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		targeting = nil
		_ = json.Unmarshal([]byte(r.PostForm.Get("targeting")), &targeting)
		_, _ = w.Write([]byte(`{"id":"as1"}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	on, off := true, false
	in := AdSetInput{Name: "n", CampaignID: "c", LifetimeBudget: 1000, Start: time.Now(), End: time.Now().Add(48 * time.Hour), OptimizationGoal: "LINK_CLICKS",
		Countries: []string{"KE"}, AgeMin: 18, AdvantageAudience: &on, Interests: []Interest{{ID: "1", Name: "Skin care"}, {ID: "1"}, {Name: "no id"}, {ID: "2", Name: "Beauty"}}}
	send := func() map[string]any {
		t.Helper()
		if _, err := c.CreateAdSet(context.Background(), "tok", "9", in); err != nil {
			t.Fatal(err)
		}
		return targeting
	}
	got := send()
	spec, _ := got["flexible_spec"].([]any)
	if len(spec) != 1 || !HasDetailedTargeting(got) {
		t.Fatalf("spec %v", got)
	}
	if list, _ := spec[0].(map[string]any)["interests"].([]any); len(list) != 2 {
		t.Fatalf("repeats and entries without an id are dropped: %v", list)
	}
	in.AdvantageAudience = &off
	if got := send(); HasDetailedTargeting(got) {
		t.Fatalf("without Advantage+ audience interests would limit the ad: %v", got)
	}
	in.AdvantageAudience, in.Interests = &on, nil
	if got := send(); HasDetailedTargeting(got) {
		t.Fatalf("no interests, no spec: %v", got)
	}
}

func TestWithInterestsKeepsTheSpec(t *testing.T) {
	was := map[string]any{"age_min": float64(18)}
	next := WithInterests(was, []Interest{{ID: "1"}})
	if len(was) != 1 || next["age_min"] != float64(18) || next["flexible_spec"] == nil {
		t.Fatalf("was %v next %v", was, next)
	}
	long := make([]Interest, 0, 12)
	for i := range 12 {
		long = append(long, Interest{ID: fmt.Sprint(i)})
	}
	if n := len(cleanInterests(long)); n != MaxInterests {
		t.Fatalf("%d interests", n)
	}
}

func TestLoginEnded(t *testing.T) {
	dead := fmt.Errorf("meta campaigns: %w", &GraphError{Status: 400, Code: 190, Subcode: 460, Message: "The session has been invalidated"})
	if !LoginEnded(dead) || LoginEnded(&GraphError{Status: 500, Code: 2}) || LoginEnded(errors.New("timeout")) || LoginEnded(nil) {
		t.Fatal("only code 190 is a dead login")
	}
}
