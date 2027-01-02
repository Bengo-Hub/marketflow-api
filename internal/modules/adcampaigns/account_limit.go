package adcampaigns

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
)

// Fix codes of an ad account that cannot spend more: its own limit, or on a prepaid account the money
// loaded on it (adsmanager.AccountMoney).
const (
	codeLimitUsed = adsmanager.RemedySpendLimit
	codeLimitNear = "ACCOUNT_LIMIT_ENDS_IT"
	codeMoneyUsed = "ACCOUNT_MONEY_USED_UP"
	codeMoneyNear = "ACCOUNT_MONEY_ENDS_IT"
)

// limitDays is how many days of a daily budget the account must still be able to pay.
const limitDays = 2

// Diagnose says when the ad account's limit or its money ends this campaign before its budget does. The
// Boost window says so before the start; on 2027-01-01 a running ad of KES 2,600 had KES 431 left and its
// page did not mention it. Meta stops every ad of the account then.
func (s metaSource) Diagnose(ctx context.Context, acc *ent.ConnectedAccount, externalID string, row Row) []Fix {
	if row.Status != StatusActive && row.Status != StatusInReview {
		return nil
	}
	tok, err := s.token(ctx, acc)
	if err != nil {
		return nil
	}
	return s.limitFixes(ctx, tok, acc.ExternalID, externalID, row.Spend)
}

func (s metaSource) limitFixes(ctx context.Context, tok, act, campaignID string, spent float64) []Fix {
	a, err := s.client.AdAccountHealth(ctx, tok, act)
	if err != nil {
		return nil
	}
	m, known := adsmanager.MoneyLeft(a)
	if !known {
		return nil
	}
	ahead := -1.0 // not read
	if cb, err := s.client.ReadCampaignBudget(ctx, tok, campaignID); err == nil {
		ahead = budgetAhead(cb, meta.Offset(a.Currency), spent)
	}
	lacks := int64(math.Ceil(ahead - float64(m.Left)))
	if m.Left == 0 {
		return []Fix{s.stopped(ctx, act, a, m, max(lacks, 0))}
	}
	if lacks <= 0 {
		return nil
	}
	if m.Prepaid {
		return []Fix{{Code: codeMoneyNear, Severity: sevLimiting, Title: "The money on the ad account will not last for this ad",
			Fix: fmt.Sprintf("You pay Meta before ads run. %s %d is left on the ad account, and this ad still has %s %.0f to spend. Meta stops every ad of the account once the money is used up.",
				m.Currency, m.Left, m.Currency, ahead),
			Steps: s.addMoney(ctx, a, lacks), Links: adsmanager.AddMoneyLinks(act)}}
	}
	return []Fix{{Code: codeLimitNear, Severity: sevLimiting, Title: "Meta will stop this ad early",
		Fix: fmt.Sprintf("The ad account's own spending limit leaves %s %d, and this ad still has %s %.0f to spend. Meta stops every ad of the account once the limit is reached.",
			m.Currency, m.Left, m.Currency, ahead),
		Steps: limitSteps, Links: adsmanager.RaiseLimitLinks(act)}}
}

var limitSteps = append(slices.Clone(adsmanager.RaiseLimitSteps),
	"Meta needs about 15 minutes for a change. Then it shows the ads again. The budget of each ad stays as it is.")

// stopped is the fix of an account that can spend nothing more. lacks is what this ad still needs, 0
// when that is not known.
func (s metaSource) stopped(ctx context.Context, act string, a *meta.AdAccount, m adsmanager.AccountMoney, lacks int64) Fix {
	if m.Prepaid {
		return Fix{Code: codeMoneyUsed, Severity: sevBlocking, Title: "The money on the ad account is used up",
			Fix:   fmt.Sprintf("You pay Meta before ads run. The %s %d you loaded so far is spent, so Meta shows no ad of this account until you add money.", m.Currency, m.Total),
			Steps: s.addMoney(ctx, a, lacks), Links: adsmanager.AddMoneyLinks(act)}
	}
	return Fix{Code: codeLimitUsed, Severity: sevBlocking, Title: "The ad account's own spending limit is used up",
		Fix:   "Meta shows no ad of this account until the limit is higher. It is a limit on the account, not the budget of this ad.",
		Steps: limitSteps, Links: adsmanager.RaiseLimitLinks(act)}
}

func (s metaSource) addMoney(ctx context.Context, a *meta.AdAccount, lacks int64) []string {
	return append(adsmanager.AddMoneySteps(a.Currency, lacks, adsmanager.PrepaidTax(ctx, s.db, a)),
		"Meta shows the ads again once the money is there. The budget of each ad stays as it is, and there is nothing to press here.")
}

// stopAtLimit marks the running campaigns of an account that can spend nothing more. Meta goes on
// calling them active, so on 2027-01-01 the list said "Active" about three ads nobody saw any more.
func (s metaSource) stopAtLimit(ctx context.Context, tok, act string, rows []Row) {
	if !slices.ContainsFunc(rows, func(r Row) bool { return r.Status == StatusActive }) {
		return
	}
	a, err := s.client.AdAccountHealth(ctx, tok, act)
	if err != nil {
		return
	}
	m, known := adsmanager.MoneyLeft(a)
	if !known || m.Left > 0 {
		return
	}
	f := s.stopped(ctx, act, a, m, 0)
	for i := range rows {
		r := &rows[i]
		if r.Status != StatusActive {
			continue
		}
		r.Status = StatusNotDelivering
		r.Fixes = append([]Fix{f}, r.Fixes...)
		r.StatusReasons = append([]string{f.Title}, r.StatusReasons...)
		r.StatusCodes = append([]string{f.Code}, r.StatusCodes...)
	}
}

// limitRecheck is how long a stored read that says "used up" counts. Whoever has just raised the limit
// or added money sees their ads running again on the next look, not half an hour later.
const limitRecheck = 2 * time.Minute

func (c cachedRead) limitStale(now time.Time) bool {
	return now.Sub(c.ReadAt) > limitRecheck && slices.ContainsFunc(c.Rows, func(r Row) bool {
		return r.Platform == Meta && (slices.Contains(r.StatusCodes, codeLimitUsed) || slices.Contains(r.StatusCodes, codeMoneyUsed))
	})
}

// budgetAhead is what a campaign may still spend: the rest of a total budget, or limitDays of a daily
// one. The budget stands on the campaign or on its ad sets.
func budgetAhead(cb *meta.CampaignBudget, offset, spent float64) float64 {
	total, daily := meta.Num(cb.LifetimeBudget), meta.Num(cb.DailyBudget)
	for _, a := range cb.AdSets.Data {
		if a.Status != "DELETED" && a.Status != "ARCHIVED" {
			total += meta.Num(a.LifetimeBudget)
			daily += meta.Num(a.DailyBudget)
		}
	}
	ahead := daily / offset * limitDays
	if total > 0 {
		ahead += max(total/offset-spent, 0)
	}
	return ahead
}
