package adcampaigns

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// Owner, 2027-01-01: an ad of KES 2,600 ran on an account with KES 431 left under its own limit.
func TestAccountLimitEndsTheAdEarly(t *testing.T) {
	const total = `{"id":"9","adsets":{"data":[{"id":"1","status":"ACTIVE","lifetime_budget":"260000"},{"id":"2","status":"DELETED","lifetime_budget":"900000"}]}}`
	const daily = `{"id":"9","daily_budget":"30000"}`
	for name, c := range map[string]struct {
		cap, spent, budget, code, says string
	}{
		"ends it early":      {"100000", "56900", total, codeLimitNear, "leaves KES 431, and this ad still has KES 2418 to spend"},
		"used up":            {"100000", "100000", total, codeLimitUsed, "until the limit is higher"},
		"enough left":        {"1000000", "56900", total, "", ""},
		"no limit":           {"0", "56900", total, "", ""},
		"a day of a daily":   {"100000", "56900", daily, codeLimitNear, "still has KES 600 to spend"},
		"days enough, daily": {"200000", "56900", daily, "", ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "act_77") {
				_, _ = fmt.Fprintf(w, `{"id":"act_77","currency":"KES","spend_cap":"%s","amount_spent":"%s"}`, c.cap, c.spent)
				return
			}
			_, _ = fmt.Fprint(w, c.budget)
		}))
		got := metaSource{client: meta.NewClient("").WithBase(srv.URL, srv.Client())}.limitFixes(context.Background(), "tok", "act_77", "9", 182)
		srv.Close()
		if c.code == "" {
			if len(got) != 0 {
				t.Errorf("%s: %+v", name, got)
			}
			continue
		}
		if len(got) != 1 || got[0].Code != c.code || !strings.Contains(got[0].Fix, c.says) || len(got[0].Steps) != 3 ||
			len(got[0].Links) != 2 || got[0].Links[0].Page != "settings/ads-setup" || !strings.HasSuffix(got[0].Links[1].URL, "asset_id=77") {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// 2027-01-02: three ads had used up the KES 431 the account's limit left, and the list still said
// "Active", because Meta does.
func TestListSaysWhenTheAccountsLimitStoppedTheAds(t *testing.T) {
	for name, c := range map[string]struct {
		cap, spent, want string
	}{
		"used up":     {"100000", "100003", StatusNotDelivering},
		"cents left":  {"100000", "99950", StatusNotDelivering},
		"some left":   {"100000", "56900", StatusActive},
		"no limit":    {"0", "100003", StatusActive},
		"not read":    {"", "", StatusActive},
		"none active": {"100000", "100003", ""},
	} {
		reads := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reads++
			if c.cap == "" {
				http.Error(w, `{"error":{"message":"down","code":2}}`, http.StatusInternalServerError)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"act_77","currency":"KES","spend_cap":"%s","amount_spent":"%s"}`, c.cap, c.spent)
		}))
		rows := []Row{{Platform: Meta, Status: StatusPaused}, {Platform: Meta, Status: StatusActive, StatusCodes: []string{"DISAPPROVED"}, Fixes: []Fix{{Code: "DISAPPROVED"}}}}
		if c.want == "" {
			rows = rows[:1]
		}
		metaSource{client: meta.NewClient("").WithBase(srv.URL, srv.Client())}.stopAtLimit(context.Background(), "tok", "act_77", rows)
		srv.Close()
		if rows[0].Status != StatusPaused || len(rows[0].Fixes) != 0 {
			t.Errorf("%s: a paused ad changed: %+v", name, rows[0])
		}
		if c.want == "" {
			if reads != 0 {
				t.Errorf("%s: %d reads for an account with nothing running", name, reads)
			}
			continue
		}
		r, at := rows[1], time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
		stopped := c.want == StatusNotDelivering
		if r.Status != c.want || (r.StatusCodes[0] == codeLimitUsed) != stopped || (len(r.Fixes) == 2) != stopped {
			t.Errorf("%s: %+v", name, r)
		}
		read := cachedRead{Rows: rows, ReadAt: at}
		if read.limitStale(at.Add(time.Minute)) || read.limitStale(at.Add(3*time.Minute)) != stopped {
			t.Errorf("%s: a stored read counts for the wrong time", name)
		}
	}
}

// 2027-01-02: the steps said "Raise the limit" for a prepaid account, where the same figure is the money
// loaded on it, and Meta refused.
func TestPrepaidAccountNeedsMoneyNotALimit(t *testing.T) {
	spent := "43103"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "act_77") {
			_, _ = fmt.Fprintf(w, `{"id":"act_77","currency":"KES","is_prepay_account":true,"spend_cap":"43103","amount_spent":"%s"}`, spent)
			return
		}
		_, _ = fmt.Fprint(w, `{"id":"9","lifetime_budget":"260000"}`)
	}))
	t.Cleanup(srv.Close)
	s := metaSource{client: meta.NewClient("").WithBase(srv.URL, srv.Client())}
	check := func(f Fix, code, says, pay string) {
		t.Helper()
		all := f.Title + " " + f.Fix + " " + strings.Join(f.Steps, " ")
		if f.Code != code || !strings.Contains(f.Fix, says) || !strings.Contains(all, pay) || strings.Contains(all, "limit") ||
			len(f.Steps) != 3 || len(f.Links) != 1 || !strings.HasSuffix(f.Links[0].URL, "asset_id=77") {
			t.Errorf("%s: %+v", code, f)
		}
	}
	got := s.limitFixes(context.Background(), "tok", "act_77", "9", 100)
	if len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	check(got[0], codeMoneyUsed, "The KES 431 you loaded so far is spent", "type KES 2,900 and pay with M-Pesa")

	rows := []Row{{Platform: Meta, Status: StatusActive}}
	s.stopAtLimit(context.Background(), "tok", "act_77", rows)
	if rows[0].Status != StatusNotDelivering || len(rows[0].Fixes) != 1 {
		t.Fatalf("%+v", rows[0])
	}
	check(rows[0].Fixes[0], codeMoneyUsed, "until you add money", "KES 1,160 leaves KES 1,000")
	at := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	if !(cachedRead{Rows: rows, ReadAt: at}).limitStale(at.Add(3 * time.Minute)) {
		t.Error("money added now would show half an hour later")
	}

	spent = "13103"
	if got = s.limitFixes(context.Background(), "tok", "act_77", "9", 100); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	check(got[0], codeMoneyNear, "KES 300 is left on the ad account, and this ad still has KES 2500 to spend", "type KES 2,552")
}

// The page showed 17 clicks above and 20 in the only day below it.
func TestTotalsAreTheSumOfTheDays(t *testing.T) {
	r := Row{Impressions: 817, Clicks: 17, Conversions: 2, Spend: 71.04}
	if r.addUp(nil) || r.Clicks != 17 {
		t.Errorf("without days the row stays: %+v", r)
	}
	if !r.addUp([]Day{{Impressions: 800, Clicks: 15, Conversions: 1, Spend: 50}, {Impressions: 87, Clicks: 5, Conversions: 2, Spend: 25.5}}) ||
		r.Impressions != 887 || r.Clicks != 20 || r.Conversions != 3 || r.Spend != 75.5 {
		t.Errorf("totals: %+v", r)
	}
}

func TestStoredReadOlderThanTheLaunch(t *testing.T) {
	live := time.Date(2027, 1, 1, 11, 6, 47, 0, time.UTC)
	at := func(d time.Duration) time.Time { return live.Add(d) }
	for name, c := range map[string]struct {
		read, live, now time.Time
		want            bool
	}{
		"read before the start":       {at(-5 * time.Minute), live, at(time.Minute), true},
		"read while Meta settles":     {at(10 * time.Second), live, at(2 * time.Minute), true},
		"read seconds ago":            {at(10 * time.Second), live, at(40 * time.Second), false},
		"read once Meta settled":      {at(6 * time.Minute), live, at(25 * time.Minute), false},
		"nothing was switched on":     {at(-5 * time.Minute), time.Time{}, live, false},
		"no stored read, as an error": {time.Time{}, live, live, false},
	} {
		if got := outrun(c.read, c.live, c.now); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
