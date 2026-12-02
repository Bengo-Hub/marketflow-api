package sequences

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/bengobox/marketflow-api/internal/platform/search"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Service handles nurture sequence business logic.
type Service struct {
	client *ent.Client
	logger *zap.Logger
}

// NewService creates a new nurture sequence service.
func NewService(client *ent.Client, logger *zap.Logger) *Service {
	return &Service{
		client: client,
		logger: logger.Named("sequences"),
	}
}

// CreateInput contains the data needed to create a nurture sequence.
type CreateInput struct {
	TenantID       uuid.UUID
	Name           string
	TriggerEvent   string
	LeadTypeFilter *string
	Active         *bool
	Steps          []map[string]any
	Metadata       map[string]any
}

// UpdateInput contains the data to update a nurture sequence.
type UpdateInput struct {
	Name           *string
	TriggerEvent   *string
	LeadTypeFilter *string
	Active         *bool
	Steps          []map[string]any
	Metadata       map[string]any
}

// ListInput contains filtering/pagination for listing sequences.
type ListInput struct {
	TenantID     uuid.UUID
	TriggerEvent *string
	Active       *bool
	// Search matches the name; every word must match.
	Search string
	Limit  int
	Offset int
}

// Create creates a new nurture sequence.
func (s *Service) Create(ctx context.Context, in CreateInput) (*ent.NurtureSequence, error) {
	builder := s.client.NurtureSequence.Create().
		SetTenantID(in.TenantID).
		SetName(in.Name).
		SetTriggerEvent(in.TriggerEvent)

	if in.LeadTypeFilter != nil {
		builder.SetNillableLeadTypeFilter(in.LeadTypeFilter)
	}
	if in.Active != nil {
		builder.SetNillableActive(in.Active)
	}
	if in.Steps != nil {
		builder.SetSteps(in.Steps)
	}
	if in.Metadata != nil {
		builder.SetMetadata(in.Metadata)
	}

	result, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create sequence: %w", err)
	}

	s.logger.Info("nurture sequence created",
		zap.String("id", result.ID.String()),
		zap.String("tenant_id", in.TenantID.String()),
		zap.String("trigger_event", in.TriggerEvent),
	)

	return result, nil
}

// ErrInherited is returned when a tenant deletes the follow-up it inherits from the platform: there
// is no row of its own to delete; it switches the follow-up off or customises it instead.
var ErrInherited = errors.New("this follow-up is the platform default; switch it off in Settings, Lead response, or change it to make it your own")

// InheritedKey marks, in a response only (never stored), the platform default a tenant inherits.
const InheritedKey = "inherited"

// Get retrieves a nurture sequence by ID within a tenant, or the platform default follow-up the
// tenant inherits (marked metadata.inherited).
func (s *Service) Get(ctx context.Context, tenantID, sequenceID uuid.UUID) (*ent.NurtureSequence, error) {
	result, err := s.client.NurtureSequence.Query().
		Where(
			nurturesequence.ID(sequenceID),
			nurturesequence.TenantID(tenantID),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		if tpl := s.inherited(ctx, tenantID); tpl != nil && tpl.ID == sequenceID {
			return tpl, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("get sequence: %w", err)
	}
	leadresponse.Inherit(ctx, s.client, result)
	return result, nil
}

// inherited is the platform default follow-up the tenant uses because it has none of its own,
// marked metadata.inherited, or nil. The platform tenant's own template is never "inherited".
func (s *Service) inherited(ctx context.Context, tenantID uuid.UUID) *ent.NurtureSequence {
	tpl, err := leadresponse.FollowUpFor(ctx, s.client, tenantID)
	if err != nil || tpl == nil || tpl.TenantID == tenantID {
		return nil
	}
	meta := make(map[string]any, len(tpl.Metadata)+1)
	for k, v := range tpl.Metadata {
		meta[k] = v
	}
	meta[InheritedKey] = true
	tpl.Metadata = meta
	return tpl
}

// isInherited reports a sequence served as the platform default the tenant inherits.
func isInherited(seq *ent.NurtureSequence) bool {
	v, _ := seq.Metadata[InheritedKey].(bool)
	return v
}

// List retrieves nurture sequences with filtering and pagination.
func (s *Service) List(ctx context.Context, in ListInput) ([]*ent.NurtureSequence, int, error) {
	query := s.client.NurtureSequence.Query().
		Where(nurturesequence.TenantID(in.TenantID))
	// The platform templates live under the platform tenant's id; the Forever ones are for
	// Forever distributors only.
	if !flp.TenantIsFLP(ctx, s.client, in.TenantID) {
		query = query.Where(flp.NotPlatformFLP())
	}

	if in.TriggerEvent != nil {
		query = query.Where(nurturesequence.TriggerEventEQ(*in.TriggerEvent))
	}
	if in.Active != nil {
		query = query.Where(nurturesequence.ActiveEQ(*in.Active))
	}
	for _, t := range search.Terms(in.Search) {
		query = query.Where(nurturesequence.NameContainsFold(t))
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count sequences: %w", err)
	}

	if in.Limit <= 0 {
		in.Limit = 20
	}
	if in.Limit > 100 {
		in.Limit = 100
	}

	results, err := query.
		Order(ent.Desc(nurturesequence.FieldCreatedAt)).
		Limit(in.Limit).
		Offset(in.Offset).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list sequences: %w", err)
	}

	leadresponse.Inherit(ctx, s.client, results...)
	// The platform default follow-up the tenant inherits is listed first on the first page, once,
	// when the filters let it through.
	if in.Offset == 0 {
		if tpl := s.inherited(ctx, in.TenantID); tpl != nil && inheritedMatches(tpl, in) {
			results = append([]*ent.NurtureSequence{tpl}, results...)
			total++
		}
	}
	return results, total, nil
}

// inheritedMatches applies the list filters to the inherited follow-up.
func inheritedMatches(tpl *ent.NurtureSequence, in ListInput) bool {
	if in.TriggerEvent != nil && *in.TriggerEvent != tpl.TriggerEvent {
		return false
	}
	if in.Active != nil && *in.Active != tpl.Active {
		return false
	}
	for _, t := range search.Terms(in.Search) {
		if !strings.Contains(strings.ToLower(tpl.Name), strings.ToLower(t)) {
			return false
		}
	}
	return true
}

// Update updates a nurture sequence.
func (s *Service) Update(ctx context.Context, tenantID, sequenceID uuid.UUID, in UpdateInput) (*ent.NurtureSequence, error) {
	existing, err := s.Get(ctx, tenantID, sequenceID)
	if err != nil {
		return nil, err
	}
	// Changing the inherited platform default makes it the tenant's own (copy on write); the
	// change then applies to that row, never to the platform template.
	if isInherited(existing) {
		if existing, err = leadresponse.Customise(ctx, s.client, tenantID, in.Steps); err != nil {
			return nil, err
		}
	}

	builder := existing.Update()

	if in.Name != nil {
		builder.SetName(*in.Name)
	}
	if in.TriggerEvent != nil {
		builder.SetTriggerEvent(*in.TriggerEvent)
	}
	if in.LeadTypeFilter != nil {
		builder.SetNillableLeadTypeFilter(in.LeadTypeFilter)
	}
	if in.Active != nil {
		builder.SetActive(*in.Active)
	}
	if in.Steps != nil {
		builder.SetSteps(in.Steps)
	}
	if in.Metadata != nil {
		builder.SetMetadata(in.Metadata)
	}
	if in.Steps != nil && leadresponse.IsDefaultCopy(existing) {
		meta := existing.Metadata
		if in.Metadata != nil {
			meta = in.Metadata
		}
		builder.SetMetadata(leadresponse.InheritMeta(ctx, s.client, meta, in.Steps))
	}

	result, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("update sequence: %w", err)
	}
	leadresponse.Inherit(ctx, s.client, result)

	return result, nil
}

// SequenceAnalytics contains enrollment analytics for a sequence.
type SequenceAnalytics struct {
	TotalEnrolled  int     `json:"total_enrolled"`
	Active         int     `json:"active"`
	Completed      int     `json:"completed"`
	Dropped        int     `json:"dropped"`
	CompletionRate float64 `json:"completion_rate"`
}

// Analytics returns enrollment analytics for a given sequence.
func (s *Service) Analytics(ctx context.Context, tenantID, sequenceID uuid.UUID) (*SequenceAnalytics, error) {
	// Verify the sequence exists and belongs to the tenant.
	_, err := s.Get(ctx, tenantID, sequenceID)
	if err != nil {
		return nil, err
	}

	baseQuery := s.client.NurtureEnrollment.Query().
		Where(
			nurtureenrollment.TenantIDEQ(tenantID),
			nurtureenrollment.SequenceIDEQ(sequenceID),
		)

	totalEnrolled, _ := baseQuery.Clone().Count(ctx)
	active, _ := baseQuery.Clone().Where(nurtureenrollment.StatusEQ("active")).Count(ctx)
	completed, _ := baseQuery.Clone().Where(nurtureenrollment.StatusEQ("completed")).Count(ctx)
	dropped, _ := baseQuery.Clone().Where(nurtureenrollment.StatusEQ("dropped")).Count(ctx)

	completionRate := 0.0
	if totalEnrolled > 0 {
		completionRate = float64(completed) / float64(totalEnrolled) * 100
	}

	return &SequenceAnalytics{
		TotalEnrolled:  totalEnrolled,
		Active:         active,
		Completed:      completed,
		Dropped:        dropped,
		CompletionRate: completionRate,
	}, nil
}

// Delete deletes a nurture sequence by setting active=false.
func (s *Service) Delete(ctx context.Context, tenantID, sequenceID uuid.UUID) error {
	if tpl := s.inherited(ctx, tenantID); tpl != nil && tpl.ID == sequenceID {
		return ErrInherited
	}
	_, err := s.client.NurtureSequence.Update().
		Where(
			nurturesequence.ID(sequenceID),
			nurturesequence.TenantID(tenantID),
		).
		SetActive(false).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("delete sequence: %w", err)
	}
	return nil
}
