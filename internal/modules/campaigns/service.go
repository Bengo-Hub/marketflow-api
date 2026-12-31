package campaigns

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/search"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Service handles campaign business logic.
type Service struct {
	client      *ent.Client
	logger      *zap.Logger
	broadcaster Broadcaster
	recapLinks  bool // the customers' Year in Review links can be signed
	// recapWhatsApp is the approved WhatsApp template for recap links; empty keeps WhatsApp off.
	recapWhatsApp string
}

// NewService creates a new campaign service.
func NewService(client *ent.Client, logger *zap.Logger) *Service {
	return &Service{
		client: client,
		logger: logger.Named("campaigns"),
	}
}

// CreateInput contains the data needed to create a campaign.
type CreateInput struct {
	TenantID       uuid.UUID
	Name           string
	CampaignType   *string
	Platform       *string
	Channel        *string
	MetaCampaignID *string
	MetaAdsetID    *string
	MetaAdID       *string
	BudgetDaily    *float64
	BudgetTotal    *float64
	Currency       *string
	TargetAudience map[string]any
	FunnelID       *uuid.UUID
	StartDate      *time.Time
	EndDate        *time.Time
	Metrics        map[string]any
	Metadata       map[string]any
}

// UpdateInput contains the data to update a campaign.
type UpdateInput struct {
	Name           *string
	CampaignType   *string
	Platform       *string
	Channel        *string
	Status         *string
	MetaCampaignID *string
	MetaAdsetID    *string
	MetaAdID       *string
	BudgetDaily    *float64
	BudgetTotal    *float64
	Currency       *string
	TargetAudience map[string]any
	FunnelID       *uuid.UUID
	StartDate      *time.Time
	EndDate        *time.Time
	Metrics        map[string]any
	Metadata       map[string]any
}

// ListInput contains filtering/pagination for listing campaigns.
type ListInput struct {
	TenantID     uuid.UUID
	Status       *string
	CampaignType *string
	Platform     *string
	// Search matches the name; every word must match.
	Search string
	Limit  int
	Offset int
}

// Create creates a new campaign.
func (s *Service) Create(ctx context.Context, in CreateInput) (*ent.Campaign, error) {
	builder := s.client.Campaign.Create().
		SetTenantID(in.TenantID).
		SetName(in.Name)

	if in.CampaignType != nil {
		builder.SetNillableCampaignType(in.CampaignType)
	}
	if in.Platform != nil {
		builder.SetNillablePlatform(in.Platform)
	}
	if in.Channel != nil {
		builder.SetChannel(*in.Channel)
	}
	if in.MetaCampaignID != nil {
		builder.SetNillableMetaCampaignID(in.MetaCampaignID)
	}
	if in.MetaAdsetID != nil {
		builder.SetNillableMetaAdsetID(in.MetaAdsetID)
	}
	if in.MetaAdID != nil {
		builder.SetNillableMetaAdID(in.MetaAdID)
	}
	if in.BudgetDaily != nil {
		builder.SetNillableBudgetDaily(in.BudgetDaily)
	}
	if in.BudgetTotal != nil {
		builder.SetNillableBudgetTotal(in.BudgetTotal)
	}
	if in.Currency != nil {
		builder.SetNillableCurrency(in.Currency)
	}
	if in.TargetAudience != nil {
		builder.SetTargetAudience(in.TargetAudience)
	}
	if in.FunnelID != nil {
		builder.SetNillableFunnelID(in.FunnelID)
	}
	if in.StartDate != nil {
		builder.SetNillableStartDate(in.StartDate)
	}
	if in.EndDate != nil {
		builder.SetNillableEndDate(in.EndDate)
	}
	if in.Metrics != nil {
		builder.SetMetrics(in.Metrics)
	}
	if in.Metadata != nil {
		builder.SetMetadata(in.Metadata)
	}

	result, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create campaign: %w", err)
	}

	s.logger.Info("campaign created",
		zap.String("id", result.ID.String()),
		zap.String("tenant_id", in.TenantID.String()),
		zap.String("name", in.Name),
	)

	return result, nil
}

// Get retrieves a campaign by ID within a tenant.
func (s *Service) Get(ctx context.Context, tenantID, campaignID uuid.UUID) (*ent.Campaign, error) {
	result, err := s.client.Campaign.Query().
		Where(
			campaign.ID(campaignID),
			campaign.TenantID(tenantID),
		).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("get campaign: %w", err)
	}
	return result, nil
}

// List retrieves campaigns with filtering and pagination.
func (s *Service) List(ctx context.Context, in ListInput) ([]*ent.Campaign, int, error) {
	// The platform starter templates (scope platform) live under the platform tenant's id. They
	// are not the platform business's own campaigns, so they never show in its list (owner,
	// 2026-11-29: deleted draft templates kept appearing on Codevertex's campaigns page).
	query := s.client.Campaign.Query().
		Where(campaign.TenantID(in.TenantID), campaign.ScopeNEQ("platform"))
	// The Forever ones are for Forever distributors only.
	if !flp.TenantIsFLP(ctx, s.client, in.TenantID) {
		query = query.Where(flp.NotPlatformFLP())
	}

	if in.Status != nil {
		query = query.Where(campaign.StatusEQ(*in.Status))
	}
	if in.CampaignType != nil {
		query = query.Where(campaign.CampaignTypeEQ(*in.CampaignType))
	}
	if in.Platform != nil {
		query = query.Where(campaign.PlatformEQ(*in.Platform))
	}
	for _, t := range search.Terms(in.Search) {
		query = query.Where(campaign.NameContainsFold(t))
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count campaigns: %w", err)
	}

	if in.Limit <= 0 {
		in.Limit = 20
	}
	if in.Limit > 100 {
		in.Limit = 100
	}

	results, err := query.
		Order(ent.Desc(campaign.FieldCreatedAt)).
		Limit(in.Limit).
		Offset(in.Offset).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list campaigns: %w", err)
	}

	return results, total, nil
}

// Update updates a campaign.
func (s *Service) Update(ctx context.Context, tenantID, campaignID uuid.UUID, in UpdateInput) (*ent.Campaign, error) {
	existing, err := s.Get(ctx, tenantID, campaignID)
	if err != nil {
		return nil, err
	}

	builder := existing.Update()

	if in.Name != nil {
		builder.SetNillableName(in.Name)
	}
	if in.CampaignType != nil {
		builder.SetNillableCampaignType(in.CampaignType)
	}
	if in.Platform != nil {
		builder.SetNillablePlatform(in.Platform)
	}
	if in.Channel != nil {
		builder.SetChannel(*in.Channel)
	}
	if in.Status != nil {
		builder.SetNillableStatus(in.Status)
	}
	if in.MetaCampaignID != nil {
		builder.SetNillableMetaCampaignID(in.MetaCampaignID)
	}
	if in.MetaAdsetID != nil {
		builder.SetNillableMetaAdsetID(in.MetaAdsetID)
	}
	if in.MetaAdID != nil {
		builder.SetNillableMetaAdID(in.MetaAdID)
	}
	if in.BudgetDaily != nil {
		builder.SetNillableBudgetDaily(in.BudgetDaily)
	}
	if in.BudgetTotal != nil {
		builder.SetNillableBudgetTotal(in.BudgetTotal)
	}
	if in.Currency != nil {
		builder.SetNillableCurrency(in.Currency)
	}
	if in.TargetAudience != nil {
		builder.SetTargetAudience(in.TargetAudience)
	}
	if in.FunnelID != nil {
		builder.SetNillableFunnelID(in.FunnelID)
	}
	if in.StartDate != nil {
		builder.SetNillableStartDate(in.StartDate)
	}
	if in.EndDate != nil {
		builder.SetNillableEndDate(in.EndDate)
	}
	if in.Metrics != nil {
		builder.SetMetrics(in.Metrics)
	}
	if in.Metadata != nil {
		// Only the keys sent change (null removes one): the launch, the optimiser and the figures
		// keep their notes on the same row.
		set, err := metakeys.Set(in.Metadata)
		if err != nil {
			return nil, fmt.Errorf("update campaign: %w", err)
		}
		builder.Modify(set)
	}

	result, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("update campaign: %w", err)
	}

	return result, nil
}

// Delete soft-deletes a campaign by marking it as completed.
func (s *Service) Delete(ctx context.Context, tenantID, campaignID uuid.UUID) error {
	_, err := s.client.Campaign.Update().
		Where(
			campaign.ID(campaignID),
			campaign.TenantID(tenantID),
		).
		SetStatus("completed").
		Save(ctx)
	if err != nil {
		return fmt.Errorf("delete campaign: %w", err)
	}
	return nil
}

// ErrPlatformManaged is returned when a campaign runs on an ad platform: pause and resume it
// through the ads routes (/ads/boosts/{id}/pause|resume), which change it on the platform too.
var ErrPlatformManaged = errors.New("this campaign runs on an ad platform; pause or resume it from its boost")

// platformManaged reports whether a campaign lives on an ad platform (a boost on a connected ad
// account, or a campaign carrying a Meta id), where a status change only in our database would
// leave it spending unwatched.
func platformManaged(c *ent.Campaign) bool {
	return c.ConnectedAccountID != nil || (c.MetaCampaignID != nil && *c.MetaCampaignID != "")
}

// Pause pauses a campaign by setting status to paused.
func (s *Service) Pause(ctx context.Context, tenantID, campaignID uuid.UUID) (*ent.Campaign, error) {
	existing, err := s.Get(ctx, tenantID, campaignID)
	if err != nil {
		return nil, err
	}
	if platformManaged(existing) {
		return nil, ErrPlatformManaged
	}

	result, err := existing.Update().
		SetStatus("paused").
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("pause campaign: %w", err)
	}

	s.logger.Info("campaign paused",
		zap.String("id", campaignID.String()),
		zap.String("tenant_id", tenantID.String()),
	)

	return result, nil
}

// Resume resumes a campaign by setting status to active.
func (s *Service) Resume(ctx context.Context, tenantID, campaignID uuid.UUID) (*ent.Campaign, error) {
	existing, err := s.Get(ctx, tenantID, campaignID)
	if err != nil {
		return nil, err
	}
	if platformManaged(existing) {
		return nil, ErrPlatformManaged
	}

	result, err := existing.Update().
		SetStatus("active").
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("resume campaign: %w", err)
	}

	s.logger.Info("campaign resumed",
		zap.String("id", campaignID.String()),
		zap.String("tenant_id", tenantID.String()),
	)

	return result, nil
}

// LeadCounts returns the number of leads attributed to each of the given campaigns, in one
// grouped query (the list page shows it per row).
func (s *Service) LeadCounts(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]int, error) {
	out := make(map[uuid.UUID]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		CampaignID uuid.UUID `json:"campaign_id"`
		Count      int       `json:"count"`
	}
	err := s.client.Lead.Query().
		Where(lead.TenantID(tenantID), lead.CampaignIDIn(ids...)).
		GroupBy(lead.FieldCampaignID).
		Aggregate(ent.Count()).
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("count campaign leads: %w", err)
	}
	for _, r := range rows {
		out[r.CampaignID] = r.Count
	}
	return out, nil
}
