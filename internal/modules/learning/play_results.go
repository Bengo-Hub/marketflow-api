package learning

import (
	"context"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// What each approved video and poster did as an ad, one row for each platform it ran on, so the
// research plays (marketingos/plays.go) can be judged against the business's other ads. What they
// did as posts is in post_results.go.

// PlayKey is the version metadata key naming the play a video or poster follows.
const PlayKey = "play"

// PlayOf is the play a version (or a brief) follows, "" for none.
func PlayOf(meta map[string]any) string {
	s, _ := meta[PlayKey].(string)
	return s
}

// PlayVersion is one approved version that follows a play.
type PlayVersion struct {
	ID        uuid.UUID `json:"id"`
	Play      string    `json:"play"`
	CreatedAt time.Time `json:"created_at"`
}

// PlayVersions lists the business's approved versions that follow a play and were made after since.
func PlayVersions(ctx context.Context, db *ent.Client, tenantID uuid.UUID, since time.Time) ([]PlayVersion, error) {
	var out []PlayVersion
	err := db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.StatusEQ("approved"), creativeversion.CreatedAtGTE(since),
			func(s *entsql.Selector) {
				s.Where(sqljson.HasKey(creativeversion.FieldMetadata, sqljson.Path(PlayKey)))
			}).
		Limit(maxMetricRows).
		Modify(func(s *entsql.Selector) {
			s.Select(s.C(creativeversion.FieldID), s.C(creativeversion.FieldCreatedAt)).
				AppendSelectExprAs(entsql.Expr(s.C(creativeversion.FieldMetadata)+"->>'"+PlayKey+"'"), PlayKey)
		}).Scan(ctx, &out)
	return out, err
}

// AdResult is one version's results as an ad on one platform.
type AdResult struct {
	VersionID uuid.UUID
	Platform  string
	Play      string
	CreatedAt time.Time // when the version was made
	CreativeInsights
}

// AdResults reads what the business's videos and posters did as ads since then: Meta's from the
// results kept on each version, the other platforms' from the daily figures of the campaigns made
// from it.
func AdResults(ctx context.Context, db *ent.Client, tenantID uuid.UUID, since time.Time) ([]AdResult, error) {
	versions, err := insightVersions(ctx, db, tenantID, since)
	if err != nil {
		return nil, err
	}
	out := make([]AdResult, 0, len(versions))
	for _, v := range versions {
		out = append(out, AdResult{VersionID: v.ID, Platform: "meta", Play: PlayOf(v.Metadata), CreatedAt: v.CreatedAt,
			CreativeInsights: Total(VersionInsights(v.Metadata))})
	}
	rest, err := otherPlatforms(ctx, db, tenantID, since)
	if err != nil {
		return nil, err
	}
	return append(out, rest...), nil
}

// insightVersions are the versions that carry Meta results of their own.
func insightVersions(ctx context.Context, db *ent.Client, tenantID uuid.UUID, since time.Time) ([]*ent.CreativeVersion, error) {
	return db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.UpdatedAtGTE(since),
			func(s *entsql.Selector) {
				s.Where(sqljson.HasKey(creativeversion.FieldMetadata, sqljson.Path(InsightsKey)))
			}).
		Limit(maxMetricRows).All(ctx)
}

// otherPlatforms sums the daily figures of every platform but Meta for each version.
func otherPlatforms(ctx context.Context, db *ent.Client, tenantID uuid.UUID, since time.Time) ([]AdResult, error) {
	var rows []struct {
		CampaignID  uuid.UUID `json:"campaign_id"`
		Platform    string    `json:"platform"`
		Currency    string    `json:"currency"`
		Impressions int64     `json:"impressions"`
		Clicks      int64     `json:"clicks"`
		Results     int64     `json:"results"`
		Spend       float64   `json:"spend"`
	}
	err := db.AdMetrics.Query().
		Where(admetrics.TenantID(tenantID), admetrics.CampaignIDNotNil(), admetrics.DateGTE(since), admetrics.PlatformNEQ("meta")).
		Modify(func(s *entsql.Selector) {
			sum := func(expr string) entsql.Querier { return entsql.Expr("COALESCE(SUM(" + expr + "), 0)") }
			s.Select(s.C(admetrics.FieldCampaignID), s.C(admetrics.FieldPlatform), s.C(admetrics.FieldCurrency)).
				AppendSelectExprAs(sum(s.C(admetrics.FieldImpressions)), "impressions").
				AppendSelectExprAs(sum(s.C(admetrics.FieldClicks)), "clicks").
				AppendSelectExprAs(sum(s.C(admetrics.FieldLeads)+" + "+s.C(admetrics.FieldConversions)), "results").
				AppendSelectExprAs(sum(s.C(admetrics.FieldSpend)), "spend").
				GroupBy(s.C(admetrics.FieldCampaignID), s.C(admetrics.FieldPlatform), s.C(admetrics.FieldCurrency))
		}).Scan(ctx, &rows)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.CampaignID)
	}
	camps, err := db.Campaign.Query().
		Where(campaign.TenantIDEQ(tenantID), campaign.IDIn(ids...), campaign.CreativeVersionIDNotNil()).
		Select(campaign.FieldID, campaign.FieldCreativeVersionID).All(ctx)
	if err != nil {
		return nil, err
	}
	versionOf, versionIDs := map[uuid.UUID]uuid.UUID{}, make([]uuid.UUID, 0, len(camps))
	for _, c := range camps {
		versionOf[c.ID] = *c.CreativeVersionID
		versionIDs = append(versionIDs, *c.CreativeVersionID)
	}
	versions, err := db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.IDIn(versionIDs...)).All(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]*ent.CreativeVersion, len(versions))
	for _, v := range versions {
		byID[v.ID] = v
	}
	type slot struct {
		version  uuid.UUID
		platform string
	}
	ads := map[slot][]CreativeInsights{}
	var order []slot
	for _, r := range rows {
		v := byID[versionOf[r.CampaignID]]
		if v == nil {
			continue
		}
		k := slot{v.ID, r.Platform}
		if _, ok := ads[k]; !ok {
			order = append(order, k)
		}
		ads[k] = append(ads[k], CreativeInsights{Impressions: r.Impressions, Clicks: r.Clicks, Results: r.Results, Spend: r.Spend, Currency: r.Currency})
	}
	out := make([]AdResult, 0, len(order))
	for _, k := range order {
		v := byID[k.version]
		out = append(out, AdResult{VersionID: v.ID, Platform: k.platform, Play: PlayOf(v.Metadata), CreatedAt: v.CreatedAt, CreativeInsights: AddUp(ads[k])})
	}
	return out, nil
}
