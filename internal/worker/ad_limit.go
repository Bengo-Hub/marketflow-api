package worker

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
)

// LimitStop is an ad account on Meta that can spend nothing more, so the ads MarketFlow started have
// stopped: its own limit is reached, or on a prepaid account the money is used up.
type LimitStop struct {
	TenantID uuid.UUID
	Account  *ent.ConnectedAccount
	adsmanager.AccountMoney
	Tax float64 // percent Meta takes off money loaded, 0 when not known
	Ads []string
	At  time.Time
}

// WithLimitNotice tells the owner when an ad account's own spending limit stops their ads. Meta shows
// such ads as active, so on 2027-01-01 three ads of one business stood still and nobody was told.
func (a *AdInsights) WithLimitNotice(tell func(ctx context.Context, s LimitStop)) *AdInsights {
	a.onLimit = tell
	return a
}

// watchLimits reads each ad account with a running boost once: one request an hour for each.
func (a *AdInsights) watchLimits(ctx context.Context) {
	if a.onLimit == nil || a.accountToken == nil {
		return
	}
	now := time.Now().UTC()
	var after uuid.UUID
	for {
		accs, err := a.db.ConnectedAccount.Query().
			Where(connectedaccount.AccountTypeEQ("meta_ad_account"), connectedaccount.StatusEQ("active"), connectedaccount.IDGT(after)).
			Order(ent.Asc(connectedaccount.FieldID)).Limit(scanPage).All(ctx)
		if err != nil {
			a.logger.Warn("ad accounts not read for their limit", zap.Error(err))
			return
		}
		for _, acc := range accs {
			if ctx.Err() != nil {
				return
			}
			a.watchLimit(ctx, acc, now)
		}
		if len(accs) < scanPage {
			return
		}
		after = accs[len(accs)-1].ID
	}
}

func (a *AdInsights) watchLimit(ctx context.Context, acc *ent.ConnectedAccount, now time.Time) {
	ads, err := a.db.Campaign.Query().
		Where(campaign.TenantIDEQ(acc.TenantID), campaign.ConnectedAccountIDEQ(acc.ID), campaign.PlatformEQ("meta"),
			campaign.StatusEQ("active"), campaign.MetaCampaignIDNEQ(""),
			campaign.Or(campaign.EndDateIsNil(), campaign.EndDateGTE(now))).
		Order(ent.Desc(campaign.FieldCreatedAt)).Limit(5).Select(campaign.FieldName).Strings(ctx)
	if err != nil || len(ads) == 0 {
		return
	}
	token, ok := a.accountToken(ctx, acc)
	if !ok {
		return
	}
	h, err := a.meta.AdAccountHealth(ctx, token, acc.ExternalID)
	if err != nil {
		a.logger.Info("the limit of an ad account was not read", zap.String("account", acc.ID.String()), zap.Error(err))
		return
	}
	if m, known := adsmanager.MoneyLeft(h); known && m.Left == 0 {
		a.onLimit(ctx, LimitStop{TenantID: acc.TenantID, Account: acc, AccountMoney: m, Tax: adsmanager.PrepaidTax(ctx, a.db, h), Ads: ads, At: now})
	}
}
