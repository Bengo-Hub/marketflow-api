package adcampaigns

import (
	"context"
	"fmt"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

// A lead that came from an ad click carries the click id (gclid) but, on a booking or a funnel
// without utm tags, not the campaign. The leads attribution sweep asks Google which campaign the
// click belongs to and keeps the answer on the lead as metadata.ad_campaign, so the campaign page
// counts it even for a campaign made in Google directly, with no MarketFlow record (owner report
// 2026-12-01: "MarketFlow leads 0" on a campaign that had a booked lead).

// AdCampaignKey is the lead metadata key of the ad campaign a click was resolved to.
const AdCampaignKey = "ad_campaign"

// ClickMatch is the campaign one click belongs to.
type ClickMatch struct {
	Platform   string    `json:"platform"`
	AccountID  string    `json:"account_id"`  // the connected account's id
	ExternalID string    `json:"external_id"` // the platform's campaign id
	Name       string    `json:"name"`
	CampaignID uuid.UUID `json:"-"` // the MarketFlow record that launched it, uuid.Nil when none
}

// Metadata is the value kept under AdCampaignKey.
func (m ClickMatch) Metadata(at time.Time) map[string]any {
	return map[string]any{"platform": m.Platform, "account_id": m.AccountID, "external_id": m.ExternalID,
		"name": m.Name, "resolved_at": at.UTC().Format(time.RFC3339)}
}

// clickDays are the account days a click captured at `at` can fall on: the day before, the day
// and the day after in UTC (an account's own day runs up to 14 hours either side), never a day
// after now.
func clickDays(at, now time.Time) []time.Time {
	at = at.UTC()
	out := []time.Time{}
	for _, d := range []int{0, -1, 1} {
		day := at.AddDate(0, 0, d)
		if day.After(now.UTC()) && d > 0 {
			continue
		}
		out = append(out, day)
	}
	return out
}

// ResolveGoogleClick finds the campaign of a gclid captured at `at` in the tenant's connected
// Google Ads accounts. found is false when no account knows the click yet (Google shows a click
// some time after it happened); err is set only when every account failed to answer.
func (s *Service) ResolveGoogleClick(ctx context.Context, tid uuid.UUID, gclid string, at time.Time) (m ClickMatch, found bool, err error) {
	src, ok := s.sources[Google].(googleSource)
	if !ok || gclid == "" {
		return ClickMatch{}, false, nil
	}
	accs, err := s.db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(src.AccountType()), connectedaccount.StatusNEQ("revoked")).All(ctx)
	if err != nil {
		return ClickMatch{}, false, fmt.Errorf("read google accounts: %w", err)
	}
	var lastErr error
	failed := 0
	for _, acc := range accs {
		ads, err := src.ads(ctx, acc)
		if err != nil {
			failed++
			lastErr = err
			continue
		}
		for _, day := range clickDays(at, s.now()) {
			c, ok, err := ads.CampaignForGclid(ctx, acc.ExternalID, gclid, day)
			if err != nil {
				lastErr = err
				failed++
				break
			}
			if ok {
				m := ClickMatch{Platform: Google, AccountID: acc.ID.String(), ExternalID: c.ID, Name: c.Name}
				m.CampaignID = s.localCampaign(ctx, tid, Google, c.ID)
				return m, true, nil
			}
		}
	}
	if len(accs) > 0 && failed >= len(accs) {
		return ClickMatch{}, false, lastErr
	}
	return ClickMatch{}, false, nil
}

// localCampaign is the MarketFlow record that launched the platform campaign, uuid.Nil when none.
func (s *Service) localCampaign(ctx context.Context, tid uuid.UUID, platform, ext string) uuid.UUID {
	locals, err := s.db.Campaign.Query().Where(campaign.TenantID(tid), campaign.PlatformEQ(platform)).Limit(500).All(ctx)
	if err != nil {
		return uuid.Nil
	}
	for _, c := range locals {
		if externalIDOf(c) == ext {
			return c.ID
		}
	}
	return uuid.Nil
}

// clickLeadCounts counts the leads resolved to a platform campaign (metadata.ad_campaign) that have
// no MarketFlow campaign record (campaign_id empty), by "platform:external id". Leads with a record
// are counted by leadCounts, so no lead is counted twice.
func (s *Service) clickLeadCounts(ctx context.Context, tid uuid.UUID) map[string]int {
	out := map[string]int{}
	rows, err := s.db.Lead.Query().Where(lead.TenantID(tid), lead.CampaignIDIsNil(), func(sel *entsql.Selector) {
		sel.Where(sqljson.HasKey(lead.FieldMetadata, sqljson.Path(AdCampaignKey, "external_id")))
	}).Select(lead.FieldMetadata).Limit(20000).All(ctx)
	if err != nil {
		s.logger.Warn("click lead counts", zap.Error(err))
		return out
	}
	for _, l := range rows {
		ac, _ := l.Metadata[AdCampaignKey].(map[string]any)
		p, _ := ac["platform"].(string)
		ext, _ := ac["external_id"].(string)
		if p != "" && ext != "" {
			out[p+":"+ext]++
		}
	}
	return out
}
