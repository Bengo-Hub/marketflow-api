package meta

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Meta's "Customer lifecycle strategy" is answered for a sales ad set, and an account that refuses the
// field still gets its ad set. Any other refusal is passed on after one call.
func TestAdSetGoal(t *testing.T) {
	const refused = `{"error":{"message":"Invalid parameter","code":100,"error_subcode":1870252}}`
	start := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		all     bool
		answers []string // one a call; the last one stays
		goals   []string // ad_set_goal of each call
		ok      bool
	}{
		"taken":                      {true, []string{`{"id":"as1"}`}, []string{`{"type":0}`}, true},
		"refused, then without":      {true, []string{refused, `{"id":"as1"}`}, []string{`{"type":0}`, ""}, true},
		"refused for another reason": {true, []string{`{"error":{"message":"Budget too low","code":100,"error_subcode":1885272}}`}, []string{`{"type":0}`}, false},
		"not a sales ad set":         {false, []string{`{"id":"as1"}`}, []string{""}, true},
	} {
		var goals []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			f, _ := url.ParseQuery(string(b))
			goals = append(goals, f.Get("ad_set_goal"))
			a := tc.answers[min(len(goals), len(tc.answers))-1]
			if strings.Contains(a, `"error"`) {
				w.WriteHeader(http.StatusBadRequest)
			}
			_, _ = w.Write([]byte(a))
		}))
		c := NewClient("")
		c.baseURL = srv.URL
		id, err := c.CreateAdSet(context.Background(), "t", "act_77", AdSetInput{Name: "Omega", CampaignID: "c1", LifetimeBudget: 260000,
			Start: start, End: start.AddDate(0, 0, 4), OptimizationGoal: "CONVERSATIONS", DestinationType: "WHATSAPP", PageID: "pg1",
			Countries: []string{"KE"}, AllAudiences: tc.all})
		srv.Close()
		if (err == nil && id == "as1") != tc.ok || strings.Join(goals, "|") != strings.Join(tc.goals, "|") || len(goals) != len(tc.goals) {
			t.Errorf("%s: id %q, err %v, goals %q", name, id, err, goals)
		}
	}
}
