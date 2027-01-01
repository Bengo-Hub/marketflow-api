package worker

import (
	"context"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
)

// googleOutsideEvery is how often the campaigns made outside MarketFlow are read: one request per
// connected account, so yesterday is complete when the morning brief is written.
const googleOutsideEvery = 3 * time.Hour

// syncOutside stores the days of the campaigns a business made in Google Ads itself.
func (j *GoogleAdMetrics) syncOutside(ctx context.Context) {
	extra, err := j.extra(ctx)
	if err != nil {
		j.logger.Debug("google campaigns made outside not read: no platform Google Ads client", zap.Error(err))
		return
	}
	eachAdAccount(ctx, j.db, googleads.AccountType, j.logger, func(acc *ent.ConnectedAccount) error {
		ads, err := j.adsFor(ctx, extra, acc)
		if err != nil {
			return err
		}
		return j.storeOutside(ctx, acc, ads)
	})
}

// storeOutside writes one row per day of every campaign on the account that MarketFlow did not
// create.
func (j *GoogleAdMetrics) storeOutside(ctx context.Context, acc *ent.ConnectedAccount, ads google.Ads) error {
	own, err := j.ownCampaigns(ctx, acc.TenantID)
	if err != nil {
		return err
	}
	days, err := ads.AccountDays(ctx, acc.ExternalID, j.now().AddDate(0, 0, -googleMetricsBack), j.now())
	if err != nil {
		return err
	}
	cur, _ := acc.Metadata["currency"].(string)
	if cur == "" {
		cur = "USD"
	}
	rows := make([]*ent.AdMetricsCreate, 0, len(days))
	for _, d := range days {
		if own[d.ID] {
			continue
		}
		rows = append(rows, j.day(acc.TenantID, cur, d).
			SetRaw(map[string]any{"name": d.Name, "status": d.Status, "channel": d.Channel, "account": acc.ExternalID}))
	}
	return storeOutsideDays(ctx, j.db, rows)
}

// ownCampaigns are Google's ids of the campaigns MarketFlow created for the business. Their days
// are stored under our own campaign.
func (j *GoogleAdMetrics) ownCampaigns(ctx context.Context, tenantID uuid.UUID) (map[string]bool, error) {
	var resources []string
	err := j.db.Campaign.Query().Where(campaign.TenantIDEQ(tenantID), campaign.PlatformEQ("google")).
		Modify(func(s *entsql.Selector) {
			path := s.C(campaign.FieldMetadata) + "->'google'->>'campaign_resource'"
			s.Where(entsql.P(func(b *entsql.Builder) { b.WriteString(path + " <> ''") }))
			s.SelectExpr(entsql.Raw(path))
		}).Scan(ctx, &resources)
	if err != nil {
		return nil, err
	}
	own := make(map[string]bool, len(resources))
	for _, r := range resources {
		own[r[strings.LastIndex(r, "/")+1:]] = true
	}
	return own, nil
}
