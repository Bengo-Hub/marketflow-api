// Package adfigures reads the stored daily ad figures of campaigns a business made on the ad
// platform itself, so every report names and counts them the same way.
package adfigures

import (
	"context"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
)

// maxOutside bounds the campaigns one read returns, most spend first.
const maxOutside = 50

// Campaign is one campaign made outside MarketFlow with its figures over the period. Results are
// the leads or sales the platform itself counted: MarketFlow cannot tie them to its own leads.
type Campaign struct {
	ExternalID  string  `json:"external_campaign_id"`
	Platform    string  `json:"platform"`
	Name        string  `json:"name"`
	Status      string  `json:"status"`
	Currency    string  `json:"currency"`
	Impressions int64   `json:"impressions"`
	Clicks      int64   `json:"clicks"`
	Results     int64   `json:"results"`
	Spend       float64 `json:"spend"`
	// CostPerResult is 0 without a result.
	CostPerResult float64 `json:"cost_per_result"`
}

// Outside sums the days in [since, until) per campaign. The name and the status are the newest
// day's.
func Outside(ctx context.Context, db *ent.Client, tenantID uuid.UUID, since, until time.Time) ([]Campaign, error) {
	rows := []Campaign{}
	err := db.AdMetrics.Query().
		Where(admetrics.TenantID(tenantID), admetrics.CampaignIDIsNil(), admetrics.ExternalCampaignIDNEQ(""),
			admetrics.DateGTE(since), admetrics.DateLT(until)).
		Modify(func(s *entsql.Selector) {
			raw, date := s.C(admetrics.FieldRaw), s.C(admetrics.FieldDate)
			sum := func(expr string) entsql.Querier { return entsql.Raw("COALESCE(SUM(" + expr + "), 0)") }
			newest := func(expr string) entsql.Querier {
				return entsql.Raw("COALESCE((ARRAY_AGG(" + expr + " ORDER BY " + date + " DESC))[1], '')")
			}
			s.Select(s.C(admetrics.FieldExternalCampaignID), s.C(admetrics.FieldPlatform)).
				AppendSelectExprAs(newest(raw+"->>'name'"), "name").
				AppendSelectExprAs(newest(raw+"->>'status'"), "status").
				AppendSelectExprAs(newest(s.C(admetrics.FieldCurrency)), "currency").
				AppendSelectExprAs(sum(s.C(admetrics.FieldImpressions)), "impressions").
				AppendSelectExprAs(sum(s.C(admetrics.FieldClicks)), "clicks").
				AppendSelectExprAs(sum(s.C(admetrics.FieldLeads)+" + "+s.C(admetrics.FieldConversions)), "results").
				AppendSelectExprAs(sum(s.C(admetrics.FieldSpend)), "spend").
				GroupBy(s.C(admetrics.FieldExternalCampaignID), s.C(admetrics.FieldPlatform)).
				OrderBy(entsql.Desc("spend")).Limit(maxOutside)
		}).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		c := &rows[i]
		c.Status = ourStatus(c.Status)
		if c.Name == "" {
			c.Name = "Campaign " + c.ExternalID
		}
		if c.Results > 0 {
			c.CostPerResult = c.Spend / float64(c.Results)
		}
	}
	return rows, nil
}

// ourStatus says a platform's status with MarketFlow's word for it.
func ourStatus(s string) string {
	s = strings.ToLower(s)
	if s == "enabled" {
		return "active"
	}
	return s
}
