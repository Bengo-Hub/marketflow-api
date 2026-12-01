package adcampaigns

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// CheckDailyRaise answers whether raising a running campaign's daily budget to newDaily (in the
// account's currency) keeps it within the business's Run ads cap, by the same whole-campaign rule
// the budget card uses (withinRunAdsCap: what the campaign can spend in total, from its spend so
// far, limit and end date, never above the cap). Google's budget recommendations go through it
// too, so one rule bounds every raise (owner, 2026-12-01). A nil answer allows the raise; a
// *BudgetError says why not.
func (s *Service) CheckDailyRaise(ctx context.Context, tid uuid.UUID, platform, accountID, ext string, newDaily float64) error {
	acc, bs, err := s.budgetSource(ctx, tid, platform, accountID)
	if err != nil {
		return err
	}
	cur, err := s.readBudget(ctx, acc, bs, ext)
	if err != nil {
		return err
	}
	runCap, _ := s.runAdsCap(ctx, tid, cur.Currency)
	return withinRunAdsCap(cur, BudgetChange{Daily: &newDaily}, runCap, nil)
}

// RaiseCheckFor adapts CheckDailyRaise to adsetup.Handler.RaiseCheck for Google campaigns: a
// refusal by the rule comes back as its words, anything else as an error. Nil s gives nil.
func RaiseCheckFor(s *Service) func(ctx context.Context, tid uuid.UUID, accountID, campaignID string, daily float64) (string, error) {
	if s == nil {
		return nil
	}
	return func(ctx context.Context, tid uuid.UUID, accountID, campaignID string, daily float64) (string, error) {
		err := s.CheckDailyRaise(ctx, tid, Google, accountID, campaignID, daily)
		var be *BudgetError
		if errors.As(err, &be) {
			return be.Error(), nil
		}
		return "", err
	}
}
