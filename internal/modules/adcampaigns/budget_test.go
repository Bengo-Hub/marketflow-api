package adcampaigns

import (
	"errors"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }
func sp(v string) *string    { return &v }

// What lowers spend applies at once; what can raise it waits: a higher budget or limit, no
// limit, a later end or no end.
func TestSplitLowerAndRaise(t *testing.T) {
	cur := Budget{Daily: 20, Cap: 300, EndDate: "2026-12-20"}
	lower, raise := split(cur, BudgetChange{Daily: f64(15), Cap: f64(400), EndDate: sp("2026-12-10")})
	if lower.Daily == nil || lower.EndDate == nil || lower.Cap != nil || raise.Cap == nil || raise.Daily != nil {
		t.Fatalf("lower %+v raise %+v", lower, raise)
	}
	_, raise = split(cur, BudgetChange{Cap: f64(0), EndDate: sp("")})
	if raise.Cap == nil || raise.EndDate == nil {
		t.Fatalf("removing the limit and the end must wait: %+v", raise)
	}
	lower, _ = split(Budget{Daily: 20}, BudgetChange{Cap: f64(100), EndDate: sp("2026-12-31")})
	if lower.Cap == nil || lower.EndDate == nil {
		t.Fatalf("a first limit and a first end lower spend: %+v", lower)
	}
	lower, raise = split(cur, BudgetChange{Daily: f64(20.001), EndDate: sp("2026-12-20")})
	if !lower.empty() || !raise.empty() {
		t.Fatal("unchanged values are no change")
	}
}

// The Run ads cap bounds the whole result: the limit, else the daily budget over the days left;
// with neither a limit nor an end there is no bound, so it is refused.
func TestWithinRunAdsCap(t *testing.T) {
	cur := Budget{Currency: "USD", Daily: 20, Spent: 50, Today: "2026-12-01", EndDate: "2026-12-05"}
	if err := withinRunAdsCap(cur, BudgetChange{Daily: f64(30)}, 0, nil); err != nil {
		t.Fatalf("no Run ads cap: %v", err)
	}
	// 50 spent + 30 x 5 days = 200.
	if err := withinRunAdsCap(cur, BudgetChange{Daily: f64(30)}, 200, nil); err != nil {
		t.Fatalf("at the cap: %v", err)
	}
	var be *BudgetError
	if err := withinRunAdsCap(cur, BudgetChange{Daily: f64(31)}, 200, nil); !errors.As(err, &be) || be.Code != "over_run_ads_cap" {
		t.Fatalf("over: %v", err)
	}
	if err := withinRunAdsCap(cur, BudgetChange{EndDate: sp("")}, 200, nil); !errors.As(err, &be) {
		t.Fatalf("no end and no limit: %v", err)
	}
	if err := withinRunAdsCap(cur, BudgetChange{EndDate: sp(""), Cap: f64(180)}, 200, nil); err != nil {
		t.Fatalf("a limit under the cap bounds it: %v", err)
	}
}

// The checks refuse what the platform would: a limit at or under the spend (Meta 10% above it),
// a past end, a daily budget under the minimum, and a lifetime budget without an end.
func TestCheck(t *testing.T) {
	s := &Service{}
	cur := Budget{Platform: Meta, Currency: "KES", Mode: ModeTotal, Total: 5000, Cap: 5000, Spent: 1000, SpendFloor: 1.1, MinDaily: 300,
		Today: "2026-12-01", EndDate: "2026-12-10", Can: Abilities{Cap: true, End: true}}
	for name, ch := range map[string]BudgetChange{
		"under 110% of spend":   {Cap: f64(1050)},
		"remove lifetime":       {Cap: f64(0)},
		"past end":              {EndDate: sp("2026-11-30")},
		"no end with lifetime":  {EndDate: sp("")},
		"daily not changeable":  {Daily: f64(500)},
		"too little a day left": {Cap: f64(2000)}, // 1000 over 10 days is 100 a day, under 300
	} {
		if err := s.check(cur, ch); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
	if err := s.check(cur, BudgetChange{Cap: f64(4500), EndDate: sp("2026-12-08")}); err != nil {
		t.Errorf("a fair change refused: %v", err)
	}
	tt := Budget{Platform: TikTok, Currency: "USD", Mode: ModeTotal, Total: 300, Cap: 300, Today: "2026-12-01", EndDate: "2026-12-08", EndBy: ByPlatform,
		SpendFloor: 1.05, Can: Abilities{Cap: true, End: true}}
	if err := s.check(tt, BudgetChange{EndDate: sp("2026-12-09")}); err == nil {
		t.Error("a later TikTok end must be a step in Ads Manager")
	}
	if err := s.check(tt, BudgetChange{EndDate: sp("2026-12-04")}); err != nil {
		t.Errorf("an earlier TikTok end is held by MarketFlow: %v", err)
	}
}

// The guard stops a campaign at the end of its last day or once the spend reaches the limit,
// never on a spend it could not read.
func TestDue(t *testing.T) {
	now := time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC)
	if due(Hold{EndAt: "2026-12-05T20:59:59Z"}, Budget{}, now) != "end" {
		t.Error("end passed")
	}
	if due(Hold{EndAt: "2026-12-05T21:59:59Z"}, Budget{}, now) != "" {
		t.Error("end not yet")
	}
	if due(Hold{Cap: 100}, Budget{Spent: 100, SpendKnown: true}, now) != "cap" {
		t.Error("cap reached")
	}
	if due(Hold{Cap: 100}, Budget{Spent: 150}, now) != "" {
		t.Error("an unread spend must not pause")
	}
}

func TestReadBackAndOffsets(t *testing.T) {
	if err := readBack(Budget{Daily: 15, Cap: 300, EndDate: "2026-12-20"}, BudgetChange{Daily: f64(15), Cap: f64(300.004), EndDate: sp("2026-12-20")}); err != nil {
		t.Fatal(err)
	}
	if err := readBack(Budget{Daily: 20}, BudgetChange{Daily: f64(15)}); err == nil {
		t.Fatal("a platform still showing the old budget must fail the read-back")
	}
	if tzOffset(3) != "+0300" || tzOffset(5.5) != "+0530" || tzOffset(-4) != "-0400" || tzOffset(0) != "+0000" {
		t.Fatal("time zone offsets")
	}
	if daysLeft("2026-12-01", "2026-12-05") != 5 || daysLeft("2026-12-01", "") != 0 {
		t.Fatal("days left")
	}
}
