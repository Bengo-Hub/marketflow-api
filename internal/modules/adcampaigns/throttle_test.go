package adcampaigns

import (
	"strings"
	"testing"
)

// The throttle sets the lower of the owner's daily budget and what is left over the platform's
// overdelivery, and pauses when that is under the platform's lowest daily budget.
func TestThrottle(t *testing.T) {
	cases := []struct {
		name                   string
		capAmt, spent, chosen  float64
		floor, factor          float64
		daily                  float64
		throttled, pause, near bool
		on                     bool
	}{
		// 1 Dec 2026: USD 15 limit, USD 13.40 spent, daily raised to USD 10. Half of the USD 1.60
		// left is USD 0.80, under Google's USD 1 floor, so the campaign pauses.
		{name: "incident", capAmt: 15, spent: 13.40, chosen: 10, floor: 1, factor: 2, pause: true, near: true, on: true},
		{name: "incident before the raise", capAmt: 15, spent: 13.40, chosen: 5, floor: 1, factor: 2, pause: true, near: true, on: true},
		{name: "room for the owner's budget", capAmt: 300, spent: 50, chosen: 20, floor: 1, factor: 2, daily: 20, on: true},
		{name: "at the edge, within", capAmt: 100, spent: 70, chosen: 15, floor: 1, factor: 2, daily: 15, on: true},
		{name: "lowered", capAmt: 100, spent: 60, chosen: 30, floor: 1, factor: 2, daily: 20, throttled: true, near: true, on: true},
		{name: "rounds down to the cent", capAmt: 15, spent: 10.01, chosen: 10, floor: 1, factor: 2, daily: 2.49, throttled: true, near: true, on: true},
		{name: "exactly the floor", capAmt: 15, spent: 13, chosen: 10, floor: 1, factor: 2, daily: 1, throttled: true, near: true, on: true},
		{name: "Meta's overdelivery", capAmt: 100, spent: 65, chosen: 30, floor: 1, factor: 1.75, daily: 20, throttled: true, near: true, on: true},
		{name: "spent past the limit", capAmt: 15, spent: 25.09, chosen: 10, floor: 1, factor: 2, pause: true, near: true, on: true},
		{name: "no limit", capAmt: 0, spent: 50, chosen: 10, floor: 1, factor: 2, daily: 10},
		{name: "a factor under 1 counts as 1", capAmt: 100, spent: 90, chosen: 20, floor: 1, factor: 0.5, daily: 10, throttled: true, near: true, on: true},
	}
	for _, c := range cases {
		p := throttle(c.capAmt, c.spent, c.chosen, c.floor, c.factor)
		if p.On != c.on || p.Pause != c.pause || p.Throttled != c.throttled || p.Near != c.near || (!c.pause && p.Daily != c.daily) {
			t.Errorf("%s: %+v", c.name, p)
		}
		// Even a full overdelivery day at the daily budget set stays within the limit.
		if c.on && !p.Pause && c.spent+p.Daily*max(c.factor, 1) > c.capAmt+0.005 {
			t.Errorf("%s: %v a day can go over the limit", c.name, p.Daily)
		}
	}
}

// The notes say plainly what MarketFlow does.
func TestThrottleNote(t *testing.T) {
	p := throttle(100, 60, 30, 1, 2)
	p.Currency, p.Platform = "USD", Google
	if n := p.note(); !strings.Contains(n, "Google Ads may spend up to twice the daily budget, so MarketFlow sets USD 20 a day until the limit is raised") {
		t.Fatalf("throttled note: %q", n)
	}
	p = throttle(15, 13.40, 10, 1, 2)
	p.Currency, p.Platform = "USD", Google
	if n := p.note(); !strings.Contains(n, "USD 1.60 left") || !strings.Contains(n, "pauses the campaign") {
		t.Fatalf("pause note: %q", n)
	}
	if n := throttle(300, 50, 20, 1, 2).note(); n != "" {
		t.Fatalf("no note without a throttle: %q", n)
	}
}

// The split, the Undo and the Run ads bound read the owner's daily budget, not the throttled one.
func TestDailyOfUsesTheOwnersChoice(t *testing.T) {
	cur := Budget{Daily: 0.8, ChosenDaily: 10}
	if lower, raise := split(cur, BudgetChange{Daily: f64(10)}); !lower.empty() || !raise.empty() {
		t.Fatalf("the owner's own budget again is no change: %+v %+v", lower, raise)
	}
	if p := prevOf(cur, BudgetChange{Daily: f64(5)}); *p.Daily != 10 {
		t.Fatalf("undo goes back to the owner's budget: %v", *p.Daily)
	}
}
