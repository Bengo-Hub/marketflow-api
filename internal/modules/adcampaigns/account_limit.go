package adcampaigns

import (
	"context"
	"fmt"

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
	f := Fix{Code: codeLimitUsed, Severity: sevBlocking, Title: "The ad account's own spending limit is used up",
		Fix: "Meta shows no ad of this account until the limit is higher. It is a limit on the account, not the budget of this ad."}
	if left > 0 {
		cb, err := s.client.ReadCampaignBudget(ctx, tok, campaignID)
		if err != nil {
			return nil
		}
		ahead := budgetAhead(cb, meta.Offset(a.Currency), spent)
		if float64(left) >= ahead {
			return nil
		}
		f = Fix{Code: codeLimitNear, Severity: sevLimiting, Title: "Meta will stop this ad early",
			Fix: fmt.Sprintf("The ad account's own spending limit leaves %s %d, and this ad still has %s %.0f to spend. Meta stops every ad of the account once the limit is reached.",
				a.Currency, left, a.Currency, ahead)}
	}
	f.Steps = []string{
		"Open Meta billing and choose this ad account.",
		"Find Account spending limit, press Edit, and raise or remove it.",
		"The ad goes on once the limit is higher. Its own budget stays as it is.",
	}
	f.Links = []adsmanager.RemedyLink{{Label: "Open Meta billing", URL: adsmanager.BillingURL(act), Step: 1}}
	return []Fix{f}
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
