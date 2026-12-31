package worker

import (
	"context"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
)

const (
	// googleOutsideEvery is how often the campaigns made outside MarketFlow are read: one request
	// per connected account, so yesterday is complete when the morning brief is written.
	googleOutsideEvery = 3 * time.Hour
	// outsideBatch bounds the rows of one insert.
	outsideBatch = 500
)

// syncOutside stores the days of the campaigns a business made in Google Ads itself. Without them
// the brief, the agents and the budget advice of a business that runs its ads in Google Ads read
// as if it had never advertised.
func (j *GoogleAdMetrics) syncOutside(ctx context.Context) {
	var extra map[string]string
	var after uuid.UUID
	for {
		accs, err := j.db.ConnectedAccount.Query().
			Where(connectedaccount.AccountTypeEQ(googleads.AccountType), connectedaccount.StatusEQ("active"), connectedaccount.IDGT(after)).
			Order(ent.Asc(connectedaccount.FieldID)).Limit(scanPage).All(ctx)
		if err != nil {
			j.logger.Warn("google ads accounts not read", zap.Error(err))
			return
		}
		if len(accs) > 0 && extra == nil {
			if extra, err = j.extra(ctx); err != nil {
				return // the platform Google Ads client is not configured
			}
		}
		for _, acc := range accs {
			if ctx.Err() != nil {
				return
			}
			if err := j.syncAccount(ctx, acc, extra); err != nil {
				j.logger.Warn("google campaigns made outside MarketFlow not stored", zap.String("account", acc.ID.String()), zap.Error(err))
			}
		}
		if len(accs) < scanPage {
			return
		}
		after = accs[len(accs)-1].ID
	}
}

// syncAccount reads one account, unless the business hid it: a hidden account is not part of its
// figures.
func (j *GoogleAdMetrics) syncAccount(ctx context.Context, acc *ent.ConnectedAccount, extra map[string]string) error {
	t, err := j.db.Tenant.Query().Where(tenant.IDEQ(acc.TenantID)).Select(tenant.FieldID, tenant.FieldMetadata).Only(ctx)
	if err != nil {
		return err
	}
	if adaccounts.Read(t.Metadata).Hidden(adaccounts.PlatformOf(acc.AccountType), acc.ExternalID) {
		return nil
	}
	ads, err := j.adsFor(ctx, extra, acc)
	if err != nil {
		return err
	}
	return j.storeOutside(ctx, acc, ads)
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
	for len(rows) > 0 {
		n := min(len(rows), outsideBatch)
		if err := j.db.AdMetrics.CreateBulk(rows[:n]...).
			OnConflict(
				entsql.ConflictColumns(admetrics.FieldTenantID, admetrics.FieldPlatform, admetrics.FieldExternalCampaignID, admetrics.FieldDate),
				entsql.ConflictWhere(entsql.IsNull(admetrics.FieldCampaignID)),
			).UpdateNewValues().Exec(ctx); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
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
