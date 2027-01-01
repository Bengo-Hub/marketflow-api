package adcampaigns

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
)

// Fix codes of the ad account's own spending limit.
const (
	codeLimitUsed = adsmanager.RemedySpendLimit
	codeLimitNear = "ACCOUNT_LIMIT_ENDS_IT"
)

// limitDays is how many days of a daily budget the limit must still leave.
const limitDays = 2

// Diagnose says when the ad account's own spending limit ends this campaign before its budget does. The
// Boost window says so before the start; on 2027-01-01 a running ad of KES 2,600 had KES 431 left and its
// page did not mention it. Meta stops every ad of the account at the limit.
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
	left, limited := adsmanager.LimitLeft(a)
	if !limited {
		return nil
	}
	if left == 0 {
		return []Fix{limitUsed(act)}
	}
	cb, err := s.client.ReadCampaignBudget(ctx, tok, campaignID)
	if err != nil {
		return nil
	}
	ahead := budgetAhead(cb, meta.Offset(a.Currency), spent)
	if float64(left) >= ahead {
		return nil
	}
	return []Fix{{Code: codeLimitNear, Severity: sevLimiting, Title: "Meta will stop this ad early",
		Fix: fmt.Sprintf("The ad account's own spending limit leaves %s %d, and this ad still has %s %.0f to spend. Meta stops every ad of the account once the limit is reached.",
			a.Currency, left, a.Currency, ahead),
		Steps: limitSteps, Links: adsmanager.RaiseLimitLinks(act)}}
}

var limitSteps = append(slices.Clone(adsmanager.RaiseLimitSteps),
	"Meta needs about 15 minutes for a change. Then it shows the ads again. The budget of each ad stays as it is.")

func limitUsed(act string) Fix {
	return Fix{Code: codeLimitUsed, Severity: sevBlocking, Title: "The ad account's own spending limit is used up",
		Fix:   "Meta shows no ad of this account until the limit is higher. It is a limit on the account, not the budget of this ad.",
		Steps: limitSteps, Links: adsmanager.RaiseLimitLinks(act)}
}

// stopAtLimit marks the running campaigns of an account whose own limit is used up. Meta goes on
// calling them active, so on 2027-01-01 the list said "Active" about three ads nobody saw any more.
func (s metaSource) stopAtLimit(ctx context.Context, tok, act string, rows []Row) {
	if !slices.ContainsFunc(rows, func(r Row) bool { return r.Status == StatusActive }) {
		return
	}
	a, err := s.client.AdAccountHealth(ctx, tok, act)
	if err != nil {
		return
	}
	if left, limited := adsmanager.LimitLeft(a); !limited || left > 0 {
		return
	}
	for i := range rows {
		r := &rows[i]
		if r.Status != StatusActive {
			continue
		}
		f := limitUsed(act)
		r.Status = StatusNotDelivering
		r.Fixes = append([]Fix{f}, r.Fixes...)
		r.StatusReasons = append([]string{f.Title}, r.StatusReasons...)
		r.StatusCodes = append([]string{f.Code}, r.StatusCodes...)
	}
}

// limitRecheck is how long a stored read that says "limit used up" counts. Whoever has just raised
// the limit sees their ads running again on the next look, not half an hour later.
const limitRecheck = 2 * time.Minute

func (c cachedRead) limitStale(now time.Time) bool {
	return now.Sub(c.ReadAt) > limitRecheck && slices.ContainsFunc(c.Rows, func(r Row) bool {
		return r.Platform == Meta && slices.Contains(r.StatusCodes, codeLimitUsed)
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
