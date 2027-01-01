package worker

import (
	"context"
	"errors"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
)

// metaOutsideEvery is how often the campaigns made in Ads Manager itself are read: two requests
// per connected account, far below Meta's limits for insights.
const metaOutsideEvery = 3 * time.Hour

// WithAccounts also stores the days of the campaigns a business made in Meta's Ads Manager.
// accountToken returns the ad account's own token.
func (a *AdInsights) WithAccounts(accountToken func(ctx context.Context, acc *ent.ConnectedAccount) (string, bool)) *AdInsights {
	a.accountToken = accountToken
	return a
}

func (a *AdInsights) syncOutside(ctx context.Context) {
	if a.accountToken == nil || !sharedcache.ClaimPeriod(ctx, "marketflow:ad-insights:outside", metaOutsideEvery) {
		return
	}
	eachAdAccount(ctx, a.db, adaccounts.TypeOf[adaccounts.Meta], a.logger, func(acc *ent.ConnectedAccount) error {
		token, ok := a.accountToken(ctx, acc)
		if !ok {
			return errors.New("the account has no usable token")
		}
		return a.storeOutside(ctx, acc, token, time.Now().UTC())
	})
}

// storeOutside writes one row per day of every campaign on the account that MarketFlow did not
// create. Meta takes past days up to the UTC date, so between midnight and 03:00 in Kenya the new
// day is still missing; the next read brings it. Pages that were read count even when a later one
// failed.
func (a *AdInsights) storeOutside(ctx context.Context, acc *ent.ConnectedAccount, token string, now time.Time) error {
	own, err := a.ownCampaigns(ctx, acc.TenantID)
	if err != nil {
		return err
	}
	days, readErr := a.meta.AccountDays(ctx, token, acc.ExternalID, now.AddDate(0, 0, -metaMetricsBack), now)
	outside := days[:0]
	for _, d := range days {
		if d.CampaignID != "" && !own[d.CampaignID] {
			outside = append(outside, d)
		}
	}
	if len(outside) == 0 {
		return readErr
	}
	states, err := a.meta.CampaignStates(ctx, token, acc.ExternalID)
	if err != nil {
		a.logger.Info("states of outside campaigns not read", zap.String("account", acc.ID.String()), zap.Error(err))
	}
	cur, _ := acc.Metadata["currency"].(string)
	rows := make([]*ent.AdMetricsCreate, 0, len(outside))
	for _, d := range outside {
		row, err := a.outsideDay(acc, d, states[d.CampaignID], cur)
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	return errors.Join(storeOutsideDays(ctx, a.db, rows), readErr)
}

func (a *AdInsights) outsideDay(acc *ent.ConnectedAccount, d meta.CampaignDay, state, currency string) (*ent.AdMetricsCreate, error) {
	day, err := time.Parse(time.DateOnly, d.Date)
	if err != nil {
		return nil, err
	}
	if d.Currency != "" {
		currency = d.Currency
	}
	spend := parseFloat(d.Spend)
	leads, conversations := d.Results()
	var cpl float64
	if n := leads + conversations; n > 0 {
		cpl = spend / float64(n)
	}
	return a.db.AdMetrics.Create().SetTenantID(acc.TenantID).SetPlatform("meta").SetExternalCampaignID(d.CampaignID).SetDate(day).
		SetImpressions(parseInt64(d.Impressions)).SetClicks(parseInt64(d.Clicks)).SetSpend(spend).
		SetLeads(leads).SetConversions(conversations).SetCtr(parseFloat(d.CTR)).SetCpl(cpl).SetCurrency(currency).
		SetRaw(map[string]any{"name": d.Name, "status": state, "account": acc.ExternalID}), nil
}

// ownCampaigns are Meta's ids of the campaigns MarketFlow created for the business.
func (a *AdInsights) ownCampaigns(ctx context.Context, tenantID uuid.UUID) (map[string]bool, error) {
	ids, err := a.db.Campaign.Query().
		Where(campaign.TenantIDEQ(tenantID), campaign.MetaCampaignIDNotNil(), campaign.MetaCampaignIDNEQ("")).
		Select(campaign.FieldMetaCampaignID).Strings(ctx)
	if err != nil {
		return nil, err
	}
	own := make(map[string]bool, len(ids))
	for _, id := range ids {
		own[id] = true
	}
	return own, nil
}
