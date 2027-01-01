package worker

import (
	"context"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
)

// Campaigns a business made on the ad platform itself, beside MarketFlow's own. Without their days
// the brief, the agents and the budget advice of a business that runs its ads there read as if it
// had never advertised. What every platform shares is here; google_ad_outside.go and
// meta_ad_outside.go read the figures.

// outsideBatch bounds the rows of one insert.
const outsideBatch = 500

// eachAdAccount calls read for every active account of one type that the business did not hide: a
// hidden account is not part of its figures. One account that fails does not stop the others.
func eachAdAccount(ctx context.Context, db *ent.Client, accountType string, logger *zap.Logger, read func(*ent.ConnectedAccount) error) {
	var after uuid.UUID
	for {
		accs, err := db.ConnectedAccount.Query().
			Where(connectedaccount.AccountTypeEQ(accountType), connectedaccount.StatusEQ("active"), connectedaccount.IDGT(after)).
			Order(ent.Asc(connectedaccount.FieldID)).Limit(scanPage).All(ctx)
		if err != nil {
			logger.Warn("ad accounts not read", zap.String("type", accountType), zap.Error(err))
			return
		}
		for _, acc := range accs {
			if ctx.Err() != nil {
				return
			}
			hidden, err := accountHidden(ctx, db, acc)
			if err == nil && !hidden {
				err = read(acc)
			}
			if err != nil {
				logger.Warn("campaigns made outside MarketFlow not stored", zap.String("account", acc.ID.String()), zap.Error(err))
			}
		}
		if len(accs) < scanPage {
			return
		}
		after = accs[len(accs)-1].ID
	}
}

func accountHidden(ctx context.Context, db *ent.Client, acc *ent.ConnectedAccount) (bool, error) {
	t, err := db.Tenant.Query().Where(tenant.IDEQ(acc.TenantID)).Select(tenant.FieldID, tenant.FieldMetadata).Only(ctx)
	if err != nil {
		return false, err
	}
	return adaccounts.Read(t.Metadata).Hidden(adaccounts.PlatformOf(acc.AccountType), acc.ExternalID), nil
}

// storeOutsideDays writes one row per campaign and day; a day read again replaces its row.
func storeOutsideDays(ctx context.Context, db *ent.Client, rows []*ent.AdMetricsCreate) error {
	for len(rows) > 0 {
		n := min(len(rows), outsideBatch)
		if err := db.AdMetrics.CreateBulk(rows[:n]...).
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
