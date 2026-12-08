package campaigns

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/shortlink"
)

// DeletePermanent removes a campaign record for good (admins only, owner 2026-11-29; the everyday
// Delete marks it completed): its ad metrics go, and its leads and short links stay, unlinked.
// Only MarketFlow's record is removed; a campaign running on Google, Meta or TikTok is managed
// there. ent's not-found error answers an unknown id or another tenant's.
func (s *Service) DeletePermanent(ctx context.Context, tenantID, campaignID uuid.UUID) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	if err := purgeCampaign(ctx, tx, tenantID, campaignID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete campaign: %w", err)
	}
	return nil
}

// PurgeRecord is DeletePermanent for callers outside this package (adcampaigns deleting a
// campaign on its platform removes MarketFlow's record the same way).
func PurgeRecord(ctx context.Context, client *ent.Client, tenantID, campaignID uuid.UUID) error {
	return (&Service{client: client}).DeletePermanent(ctx, tenantID, campaignID)
}

func purgeCampaign(ctx context.Context, tx *ent.Tx, tid, id uuid.UUID) error {
	if _, err := tx.Campaign.Query().Where(campaign.ID(id), campaign.TenantID(tid)).Only(ctx); err != nil {
		return err
	}
	if _, err := tx.AdMetrics.Delete().Where(admetrics.TenantID(tid), admetrics.CampaignID(id)).Exec(ctx); err != nil {
		return fmt.Errorf("delete campaign metrics: %w", err)
	}
	if _, err := tx.Lead.Update().Where(lead.TenantID(tid), lead.CampaignID(id)).ClearCampaignID().Save(ctx); err != nil {
		return fmt.Errorf("unlink campaign leads: %w", err)
	}
	if _, err := tx.ShortLink.Update().Where(shortlink.TenantID(tid), shortlink.CampaignID(id)).ClearCampaignID().Save(ctx); err != nil {
		return fmt.Errorf("unlink campaign short links: %w", err)
	}
	if _, err := tx.Campaign.Delete().Where(campaign.ID(id), campaign.TenantID(tid)).Exec(ctx); err != nil {
		return fmt.Errorf("delete campaign: %w", err)
	}
	return nil
}
