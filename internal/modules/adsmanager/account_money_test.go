package adsmanager

import (
	"context"
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// 2027-01-02: MarketFlow told the owner of a prepaid account to raise its limit, and Meta answered "This
// change is invalid for a prepay account". The figure was KES 500 of M-Pesa less 16% VAT.
func TestMoneyLoadedIsNoLimit(t *testing.T) {
	a := acct(true, "", nil)
	a.SpendCap, a.AmountSpent = "43103", "43103"
	q := BuildQuote(a, 4550, 7, 0)
	if q.Funding != FundingNeeded || q.Balance != 0 || q.Shortfall != 4550 || q.LimitNote != "" || q.Ready(false) || !q.Ready(true) {
		t.Errorf("used up: %+v", q)
	}
	a.SpendCap, a.AmountSpent = "600000", "50000"
	if q = BuildQuote(a, 4550, 7, 0); q.Funding != FundingPrepaid || q.Balance != 5500 || q.Shortfall != 0 || !q.Ready(false) {
		t.Errorf("covered: %+v", q)
	}
	// Nothing was ever loaded: Meta gives no figure, and the client says "I've paid" as before.
	a.SpendCap, a.AmountSpent = "0", "0"
	if q = BuildQuote(a, 4550, 7, 0); q.Funding != FundingUnknown {
		t.Errorf("no figure: %+v", q)
	}
}

func TestPrepaidTax(t *testing.T) {
	for _, c := range []struct {
		country, currency string
		want              float64
	}{{"KE", "KES", 16}, {"", "KES", 16}, {"ke", "USD", 16}, {"UG", "UGX", 0}, {"", "USD", 0}} {
		if got := PrepaidTax(context.Background(), nil, &meta.AdAccount{Country: c.country, Currency: c.currency}); got != c.want {
			t.Errorf("%s %s: %v", c.country, c.currency, got)
		}
	}
	// What two real accounts show after KES 500 and KES 300.
	for need, pay := range map[int64]int64{431: 500, 258: 300, 4500: 5220, 1000: 1160, 0: 0} {
		if got := toPay(need, 16); got != pay {
			t.Errorf("KES %d needs %d, want %d", need, got, pay)
		}
	}
	if toPay(50, 0) != 50 {
		t.Error("no tax")
	}
}

func TestAddMoneySteps(t *testing.T) {
	for name, c := range map[string]struct {
		cur  string
		need int64
		tax  float64
		says string
	}{
		"Kenya, known":   {"KES", 4500, 16, "type KES 5,220 and pay with M-Pesa or a card. Meta takes 16% tax (VAT) off first, so KES 4,500 is left for ads."},
		"Kenya, open":    {"KES", 0, 16, "type the amount and pay with M-Pesa or a card. Meta takes 16% tax (VAT) off first: KES 1,160 leaves KES 1,000 for ads."},
		"no tax known":   {"USD", 50, 0, "type USD 50 or more and pay."},
		"nothing known":  {"USD", 0, 0, "Press Add funds, type the amount and pay."},
		"half a percent": {"KES", 1000, 7.5, "type KES 1,075 and pay with M-Pesa or a card. Meta takes 7.5% tax"},
	} {
		got := AddMoneySteps(c.cur, c.need, c.tax)
		if len(got) != 2 || !strings.Contains(got[1], c.says) {
			t.Errorf("%s: %q", name, got)
		}
	}
	if l := AddMoneyLinks("act_7"); len(l) != 1 || !strings.HasSuffix(l[0].URL, "asset_id=7") || l[0].Step != 1 {
		t.Errorf("links %+v", l)
	}
}

func TestTopUpNamesTheTax(t *testing.T) {
	q := Quote{Currency: "KES", Budget: 5000, Balance: 500, Shortfall: 4500, Funding: FundingNeeded}
	if got := metaFunding(q).Detail; got != "The ad account has KES 500. Before the ad can run, add KES 4,500 on Meta." {
		t.Error(got)
	}
	q.TaxPercent = 16
	if got := metaFunding(q).Detail; !strings.Contains(got, "pay KES 5,220 on Meta: it takes 16% tax (VAT) off first, and KES 4,500 arrives") {
		t.Error(got)
	}
}
