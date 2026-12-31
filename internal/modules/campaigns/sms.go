package campaigns

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/outletview"
)

// Broadcaster hands a bulk send to notifications-api's broadcast engine.
type Broadcaster interface {
	CreateBroadcast(ctx context.Context, req notifications.BroadcastRequest) (*notifications.BroadcastResult, error)
}

// WithBroadcaster wires the broadcast engine used for campaign sends.
func (s *Service) WithBroadcaster(b Broadcaster) *Service {
	s.broadcaster = b
	return s
}

// ErrNoBroadcaster is returned when campaign sends are not wired to notifications-api.
var ErrNoBroadcaster = errors.New("campaign sending is not configured")

// SendSMSInput holds the data needed to send a bulk SMS for a campaign.
type SendSMSInput struct {
	TenantID    uuid.UUID
	CampaignID  uuid.UUID
	SegmentID   *uuid.UUID
	Message     string
	RequestedBy string
}

// SendSMSResult is the broadcast the send became.
type SendSMSResult struct {
	BroadcastID string
	Status      string
}

// SendSMS hands a campaign's bulk SMS to notifications-api's broadcast engine. The engine pages
// the tenant's contacts (or the segment's members) through MarketFlow's reach endpoint, applies
// marketing consent and opt-outs, adds the STOP line, paces the sends, and waits for the
// tenant's approval in notifications-ui. This replaced a one-event-per-contact outbox fan-out
// that loaded every contact at once and ignored the segment.
func (s *Service) SendSMS(ctx context.Context, in SendSMSInput) (*SendSMSResult, error) {
	audience := map[string]any{"type": "tenant_customers"}
	if in.SegmentID != nil {
		audience["segment_id"] = in.SegmentID.String()
	}
	return s.handOff(ctx, in.TenantID, in.CampaignID, in.RequestedBy, "sms", func(camp *ent.Campaign) map[string]any {
		return map[string]any{
			"title":    camp.Name,
			"kind":     "marketing",
			"channels": []string{"sms"},
			"content":  map[string]any{"sms": map[string]any{"body": in.Message}},
			"audience": audience,
		}
	})
}

// handOff creates the campaign's broadcast (submitted for the tenant's approval) and records its
// id on the campaign.
func (s *Service) handOff(ctx context.Context, tenantID, campaignID uuid.UUID, requestedBy, what string,
	broadcast func(camp *ent.Campaign) map[string]any) (*SendSMSResult, error) {
	if s.broadcaster == nil {
		return nil, ErrNoBroadcaster
	}
	camp, err := s.client.Campaign.Query().
		Where(campaign.ID(campaignID), campaign.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("load campaign: %w", err)
	}
	body := broadcast(camp)
	// A campaign of one outlet reaches that outlet's contacts only.
	if outlet, _ := camp.Metadata[outletview.Key].(string); outlet != "" {
		if audience, ok := body["audience"].(map[string]any); ok {
			audience["outlet_id"] = outlet
		}
	}
	res, err := s.broadcaster.CreateBroadcast(ctx, notifications.BroadcastRequest{
		TenantID:    tenantID.String(),
		RequestedBy: requestedBy,
		Source:      "marketflow",
		SourceRef:   camp.ID.String(),
		Submit:      true,
		Broadcast:   body,
	})
	if err != nil {
		return nil, err
	}

	set, err := metakeys.Set(map[string]any{"broadcast_id": res.ID})
	if err == nil {
		err = s.client.Campaign.UpdateOneID(camp.ID).Modify(set).Exec(ctx)
	}
	if err != nil {
		s.logger.Warn("campaign: could not record the broadcast id", zap.Error(err))
	}
	s.logger.Info("campaign send handed to the broadcast engine", zap.String("send", what),
		zap.String("campaign_id", camp.ID.String()), zap.String("broadcast_id", res.ID))
	return &SendSMSResult{BroadcastID: res.ID, Status: res.Status}, nil
}
