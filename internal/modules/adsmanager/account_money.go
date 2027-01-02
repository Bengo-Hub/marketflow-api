package adsmanager

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// AccountMoney is how much more an ad account can spend on Meta before every ad on it stops.
//
// Meta gives two things in the same pair of fields, spend_cap and amount_spent. On an account that
// pays after the ads run it is a limit its owner set. On a prepaid account it is the money loaded so
// far, after tax, and nobody can raise it: Meta answers "This change is invalid for a prepay account".
// Seen on 2027-01-02, when MarketFlow had told an owner to raise the limit: KES 431.03 is KES 500 less
// 16% VAT, and KES 258.62 on another account is KES 300 less 16%.
type AccountMoney struct {
	Prepaid  bool
	Total    int64 // the limit, or the money loaded, in whole units
	Left     int64
	Currency string
}

// MoneyLeft reads it; false for an account without a limit and a prepaid one Meta tells nothing about.
func MoneyLeft(a *meta.AdAccount) (AccountMoney, bool) {
	total, _ := strconv.ParseInt(strings.TrimSpace(a.SpendCap), 10, 64)
	spent, _ := strconv.ParseInt(strings.TrimSpace(a.AmountSpent), 10, 64)
	if total <= 0 {
		return AccountMoney{}, false
	}
	whole := func(minor int64) int64 { return FromMinor(strconv.FormatInt(minor, 10), a.Currency) }
	return AccountMoney{Prepaid: a.IsPrepayAccount, Total: whole(total), Left: whole(max(total-spent, 0)), Currency: a.Currency}, true
}

// KeyPrepaidTax is the tax Meta takes off money loaded on a prepaid ad account, in percent by country,
// for example {"KE":16}. Meta works it out when the account is funded
// (https://www.facebook.com/business/help/133076073434794, read 2027-01-02).
const KeyPrepaidTax = "ads.meta.prepaid_tax"

// DefaultPrepaidTax is the platform's value of KeyPrepaidTax. Other countries are added once their rate
// is seen on an account: a wrong figure makes people pay too little.
const DefaultPrepaidTax = `{"KE":16}`

// PrepaidTax is that percentage for an ad account, 0 when it is not known.
func PrepaidTax(ctx context.Context, db *ent.Client, a *meta.AdAccount) float64 {
	rates := map[string]any{"KE": 16.0}
	if db != nil {
		if m := svcconfig.Object(ctx, db, uuid.Nil, KeyPrepaidTax); m != nil {
			rates = m
		}
	}
	country := strings.ToUpper(strings.TrimSpace(a.Country))
	if country == "" && strings.EqualFold(a.Currency, "KES") {
		country = "KE"
	}
	pct, _ := rates[country].(float64)
	if pct < 0 || pct > 50 {
		return 0
	}
	return pct
}

// toPay is what to pay so that need arrives on the account after tax.
func toPay(need int64, tax float64) int64 {
	return int64(math.Ceil(float64(need)*(100+tax)/100 - 1e-6))
}

// AddMoneySteps load money on a prepaid ad account. need is what the ads still lack, 0 when that is
// not known.
func AddMoneySteps(currency string, need int64, tax float64) []string {
	pay := "and pay"
	if strings.EqualFold(currency, "KES") {
		pay = "and pay with M-Pesa or a card"
	}
	add := "Press Add funds, type the amount " + pay + "."
	pct := strconv.FormatFloat(tax, 'f', -1, 64)
	switch {
	case need > 0 && tax > 0:
		add = fmt.Sprintf("Press Add funds, type %s %s. Meta takes %s%% tax (VAT) off first, so %s is left for ads.",
			money(toPay(need, tax), currency), pay, pct, money(need, currency))
	case need > 0:
		add = fmt.Sprintf("Press Add funds, type %s or more %s.", money(need, currency), pay)
	case tax > 0:
		add += fmt.Sprintf(" Meta takes %s%% tax (VAT) off first: %s leaves %s for ads.",
			pct, money(toPay(1000, tax), currency), money(1000, currency))
	}
	return []string{"Open Meta billing with the button below and check that this ad account is chosen.", add}
}

// AddMoneyLinks are the buttons of AddMoneySteps.
func AddMoneyLinks(act string) []RemedyLink {
	return []RemedyLink{{Label: "Add money on Meta", URL: BillingURL(act), Step: 1}}
}
