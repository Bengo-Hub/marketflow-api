package activities

import (
	"context"
	"fmt"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/outbox"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Service handles activity timeline business logic.
type Service struct {
	client *ent.Client
	logger *zap.Logger
}

// NewService creates a new activity service.
func NewService(client *ent.Client, logger *zap.Logger) *Service {
	return &Service{
		client: client,
		logger: logger.Named("activities"),
	}
}

// CreateInput contains data to log an activity.
type CreateInput struct {
	TenantID        uuid.UUID
	EntityType      string // lead | contact | deal
	EntityID        uuid.UUID
	ActivityType    string // email | call | note | meeting | sms | whatsapp | order | payment | ticket_opened | ticket_resolved
	Direction       *string
	Subject         *string
	Body            *string
	Outcome         *string
	DurationMinutes *int
	PerformedBy     *uuid.UUID
	Source          *string
	ExternalRef     *string
	PerformedAt     *time.Time
	// Metadata carries extra context without a schema change (a consumed event's id, say).
	Metadata map[string]any
}

// ListInput filters activities. EntityType and EntityID are optional: empty lists the whole
// tenant's feed (the CRM Activities page), set lists one lead, contact or deal.
type ListInput struct {
	TenantID     uuid.UUID
	EntityType   string
	EntityID     uuid.UUID
	ActivityType *string
	Limit        int
	Offset       int
}

// Log creates a new activity entry. The entry and its crm.activity.logged event commit together
// (transactional outbox), so a consumer never hears of an entry that was rolled back.
func (s *Service) Log(ctx context.Context, in CreateInput) (*ent.Activity, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("log activity: begin tx: %w", err)
	}
	result, err := s.log(ctx, tx, in)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("log activity: commit: %w", err)
	}
	// A call, email, message or meeting a person on the team logged on a lead that is still new
	// marks it contacted (owner, 2026-11-24), which also ends its automatic follow-up and reminders.
	if in.EntityType == "lead" && leadresponse.CountsAsContact(in.ActivityType, in.Direction, in.PerformedBy) {
		if _, err := leadresponse.MarkContacted(ctx, s.client, in.TenantID, in.EntityID, result.PerformedAt); err != nil {
			s.logger.Warn("mark lead contacted", zap.String("lead", in.EntityID.String()), zap.Error(err))
		}
		// The person handling the lead now speaks for the business: the assistant stops answering
		// it and any follow-up ends at once (owner, 10 December 2026).
		if _, err := leadresponse.TeamTookOver(ctx, s.client, in.TenantID, in.EntityID, leadresponse.TakeoverActivity, result.PerformedAt); err != nil {
			s.logger.Warn("stop automatic messages", zap.String("lead", in.EntityID.String()), zap.Error(err))
		}
	}
	s.logger.Info("activity logged",
		zap.String("entity_type", in.EntityType),
		zap.String("entity_id", in.EntityID.String()),
		zap.String("type", in.ActivityType),
	)
	return result, nil
}

func (s *Service) log(ctx context.Context, tx *ent.Tx, in CreateInput) (*ent.Activity, error) {
	performedAt := time.Now()
	if in.PerformedAt != nil {
		performedAt = *in.PerformedAt
	}

	builder := tx.Activity.Create().
		SetTenantID(in.TenantID).
		SetEntityType(in.EntityType).
		SetEntityID(in.EntityID).
		SetActivityType(in.ActivityType).
		SetPerformedAt(performedAt)

	if in.Direction != nil {
		builder.SetNillableDirection(in.Direction)
	}
	if in.Subject != nil {
		builder.SetNillableSubject(in.Subject)
	}
	if in.Body != nil {
		builder.SetNillableBody(in.Body)
	}
	if in.Outcome != nil {
		builder.SetNillableOutcome(in.Outcome)
	}
	if in.DurationMinutes != nil {
		builder.SetNillableDurationMinutes(in.DurationMinutes)
	}
	if in.PerformedBy != nil {
		builder.SetNillablePerformedBy(in.PerformedBy)
	}
	if in.Source != nil {
		builder.SetNillableSource(in.Source)
	}
	if in.ExternalRef != nil {
		builder.SetNillableExternalRef(in.ExternalRef)
	}
	if len(in.Metadata) > 0 {
		builder.SetMetadata(in.Metadata)
	}

	result, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("log activity: %w", err)
	}
	if err := outbox.Enqueue(ctx, tx.OutboxEvent, activityLoggedEvent(result)); err != nil {
		return nil, fmt.Errorf("log activity: %w", err)
	}
	return result, nil
}

// List retrieves activities for a specific entity (polymorphic timeline).
func (s *Service) List(ctx context.Context, in ListInput) ([]*ent.Activity, int, error) {
	query := s.client.Activity.Query().Where(activity.TenantID(in.TenantID))
	if in.EntityType != "" {
		query = query.Where(activity.EntityTypeEQ(in.EntityType))
	}
	if in.EntityID != uuid.Nil {
		query = query.Where(activity.EntityID(in.EntityID))
	}

	if in.ActivityType != nil {
		query = query.Where(activity.ActivityTypeEQ(*in.ActivityType))
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count activities: %w", err)
	}

	if in.Limit <= 0 {
		in.Limit = 50
	}
	if in.Limit > 200 {
		in.Limit = 200
	}

	results, err := query.
		Order(ent.Desc(activity.FieldPerformedAt)).
		Limit(in.Limit).
		Offset(in.Offset).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list activities: %w", err)
	}
	return results, total, nil
}

// Get retrieves a single activity by ID.
func (s *Service) Get(ctx context.Context, tenantID, activityID uuid.UUID) (*ent.Activity, error) {
	result, err := s.client.Activity.Query().
		Where(activity.ID(activityID), activity.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("get activity: %w", err)
	}
	return result, nil
}

// ListSuggestions returns recent unread agent suggestions for the tenant dashboard.
func (s *Service) ListSuggestions(ctx context.Context, tenantID uuid.UUID, limit int) ([]*ent.Activity, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	src := "agent"
	atype := "suggestion"
	results, err := s.client.Activity.Query().
		Where(
			activity.TenantID(tenantID),
			activity.SourceEQ(src),
			activity.ActivityTypeEQ(atype),
			activity.IsRead(false),
		).
		Order(ent.Desc(activity.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list suggestions: %w", err)
	}
	return results, nil
}

// DismissSuggestion marks a suggestion activity as read.
func (s *Service) DismissSuggestion(ctx context.Context, tenantID, activityID uuid.UUID) error {
	n, err := s.client.Activity.Update().
		Where(
			activity.ID(activityID),
			activity.TenantID(tenantID),
			activity.SourceEQ("agent"),
			activity.ActivityTypeEQ("suggestion"),
		).
		SetIsRead(true).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("dismiss suggestion: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("suggestion not found")
	}
	return nil
}
