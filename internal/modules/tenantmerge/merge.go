// Package tenantmerge is marketflow-api's step of a tenant merge: when auth merges a business (S)
// into another (T) as one more of its outlets, this moves S's customers to T and answers auth.
// Design: auth-api docs/superpowers/specs/2026-12-19-tenant-merge-design.md; contract:
// shared-events tenantmerge.go.
//
// What moves, in one transaction:
//   - always: S's accounts, and its contacts by the person rules (contacts.MoveForTenantMerge: the
//     same person as a T contact is folded into it, the rest move with their ids and an outlet tag);
//     S's WhatsApp number and contact details are kept as the outlet's profile on T;
//   - with history: S's leads, campaigns, activities, chats, meetings, profile events, testimonials
//     and tasks, each stamped with the outlet where the table has metadata.
//
// S's own setup (pipelines, funnels, sequences, segments, agents, settings) stays on S: T's setup
// governs the merged business. S rows that would point across the two businesses once its contacts
// move (deals, nurture enrollments, leads from S's funnels) block the step with the reason, so the
// owner decides before anything moves.
package tenantmerge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/outbox"
)

// StepName is this service's step in a merge request.
const StepName = "marketflow"

// MetaOutletProfiles is the tenants.metadata key holding each outlet's own profile facts
// (whatsapp_number, contact_email, contact_phone, name), keyed by outlet id.
const MetaOutletProfiles = "outlet_profiles"

// ErrCannotMerge marks a reason the platform owner must act on. It is answered as failed at once
// instead of being retried.
var ErrCannotMerge = errors.New("cannot merge")

// markerKey is the service_configs key (tenant T) recording a merge done here, so a redelivered
// request answers again without moving anything twice.
func markerKey(mergeID uuid.UUID) string { return "tenant_merge." + mergeID.String() }

// Result is what one request did.
type Result struct {
	Rows   int            `json:"rows"`
	Moved  map[string]int `json:"moved"`
	Folded int            `json:"folded,omitempty"` // S contacts folded into T's contact for the same person
	Left   map[string]int `json:"left,omitempty"`   // S rows T already had under the same key
	// Already: done before; answered again, nothing moved. Skipped: not our step.
	Already bool `json:"-"`
	Skipped bool `json:"-"`
}

// Service runs this service's merge step.
type Service struct {
	client *ent.Client
	// ensureTenant makes sure T has its local tenants row (contacts point at it). nil skips it.
	ensureTenant func(ctx context.Context, id uuid.UUID, slug string) error
	log          *zap.Logger
}

// New builds the step. ensureTenant is the tenant syncer's GetOrSync.
func New(client *ent.Client, ensureTenant func(context.Context, uuid.UUID, string) error, log *zap.Logger) *Service {
	return &Service{client: client, ensureTenant: ensureTenant, log: log.Named("tenant-merge")}
}

// Handle runs the step and queues the completed answer in the same transaction.
func (s *Service) Handle(ctx context.Context, req eventslib.TenantMergeRequest) (Result, error) {
	st, ok := req.StepFor(StepName)
	if !ok {
		return Result{Skipped: true}, nil
	}
	if req.HQOutletID == uuid.Nil {
		return Result{}, fmt.Errorf("%w: the request names no outlet for %s", ErrCannotMerge, req.SourceSlug)
	}
	if s.ensureTenant != nil {
		if err := s.ensureTenant(ctx, req.TargetID, req.TargetSlug); err != nil {
			return Result{}, fmt.Errorf("sync %s before the merge: %w", req.TargetSlug, err)
		}
	}
	var res Result
	err := s.inTx(ctx, func(tx *ent.Tx) error {
		var err error
		if res, err = s.handleTx(ctx, tx, req, st.History); err != nil {
			return err
		}
		return outbox.Enqueue(ctx, tx.OutboxEvent, eventslib.TenantMergeAnswer(StepName, req, eventslib.TenantMergeCompleted,
			map[string]any{"rows": res.Rows, "moved": res.Moved, "folded": res.Folded, "left": res.Left}))
	})
	return res, err
}

// Fail answers auth that this step failed, with the reason.
func (s *Service) Fail(ctx context.Context, req eventslib.TenantMergeRequest, reason string) error {
	return s.inTx(ctx, func(tx *ent.Tx) error {
		return outbox.Enqueue(ctx, tx.OutboxEvent, eventslib.TenantMergeAnswer(StepName, req, eventslib.TenantMergeFailed,
			map[string]any{"reason": reason}))
	})
}

func (s *Service) inTx(ctx context.Context, fn func(*ent.Tx) error) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) handleTx(ctx context.Context, tx *ent.Tx, req eventslib.TenantMergeRequest, history bool) (Result, error) {
	// One merge at a time per target, and a done merge answers from its marker.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "tenant_merge:"+req.TargetID.String()); err != nil {
		return Result{}, err
	}
	marker, err := tx.ServiceConfig.Query().
		Where(serviceconfig.TenantID(req.TargetID), serviceconfig.ConfigKey(markerKey(req.MergeID))).Only(ctx)
	switch {
	case err == nil:
		var res Result
		if jerr := json.Unmarshal([]byte(marker.ConfigValue), &res); jerr != nil {
			return Result{}, jerr
		}
		res.Already = true
		return res, nil
	case !ent.IsNotFound(err):
		return Result{}, err
	}

	if err := blockers(ctx, tx, req, history); err != nil {
		return Result{}, err
	}
	res := Result{Moved: map[string]int{}, Left: map[string]int{}}
	add := func(table string, moved, left int) {
		if moved > 0 {
			res.Moved[table] += moved
			res.Rows += moved
		}
		if left > 0 {
			res.Left[table] += left
		}
	}
	// Accounts first: moved contacts keep pointing at their account.
	for _, m := range moves(history) {
		moved, left, err := m.run(ctx, tx, req)
		if err != nil {
			return Result{}, fmt.Errorf("move %s: %w", m.table, err)
		}
		add(m.table, moved, left)
		if m.table == "accounts" {
			c, err := contacts.MoveForTenantMerge(ctx, tx, contacts.TenantMergeMove{
				SourceID: req.SourceID, TargetID: req.TargetID, SourceSlug: req.SourceSlug, OutletID: req.HQOutletID,
			})
			if err != nil {
				return Result{}, err
			}
			add("contacts", c.Moved+c.Folded, 0)
			res.Folded = c.Folded
		}
	}
	if err := keepOutletProfile(ctx, tx, req); err != nil {
		return Result{}, err
	}
	if len(res.Left) == 0 {
		res.Left = nil
	}
	rec, err := json.Marshal(res)
	if err != nil {
		return Result{}, err
	}
	if err := tx.ServiceConfig.Create().SetTenantID(req.TargetID).SetConfigKey(markerKey(req.MergeID)).
		SetConfigValue(string(rec)).SetConfigType("json").
		SetDescription("Tenant merge " + req.SourceSlug + " into " + req.TargetSlug).Exec(ctx); err != nil {
		return Result{}, err
	}
	return res, nil
}

// blockers refuses the step while S holds rows that would point across the two businesses once
// its contacts move.
func blockers(ctx context.Context, tx *ent.Tx, req eventslib.TenantMergeRequest, history bool) error {
	checks := []struct{ query, what string }{
		{`SELECT count(*) FROM deals WHERE tenant_id = $1`, "deals in its own pipeline"},
		{`SELECT count(*) FROM nurture_enrollments WHERE tenant_id = $1`, "contacts enrolled in its own nurture sequences"},
	}
	if history {
		checks = append(checks, struct{ query, what string }{
			`SELECT count(*) FROM leads WHERE tenant_id = $1 AND funnel_id IS NOT NULL`, "leads from its own funnels"})
	}
	var found []string
	for _, c := range checks {
		n, err := count(ctx, tx, c.query, req.SourceID)
		if err != nil {
			return err
		}
		if n > 0 {
			found = append(found, fmt.Sprintf("%d %s", n, c.what))
		}
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s still has %s; marketflow cannot move these yet", ErrCannotMerge, req.SourceSlug, strings.Join(found, ", "))
}

// keepOutletProfile keeps S's own WhatsApp number and contact details as the outlet's profile on
// T, so the outlet still has them after S stops being a business of its own.
func keepOutletProfile(ctx context.Context, tx *ent.Tx, req eventslib.TenantMergeRequest) error {
	src, err := tx.Tenant.Get(ctx, req.SourceID)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	profile := map[string]any{}
	set := func(key, value string) {
		if v := strings.TrimSpace(value); v != "" {
			profile[key] = v
		}
	}
	if src.WhatsappNumber != nil {
		set("whatsapp_number", *src.WhatsappNumber)
	}
	for _, key := range []string{"contact_email", "contact_phone"} {
		if v, ok := src.Metadata[key].(string); ok {
			set(key, v)
		}
	}
	if len(profile) == 0 {
		return nil
	}
	set("name", src.Name)
	tgt, err := tx.Tenant.Get(ctx, req.TargetID)
	if err != nil {
		return err
	}
	md := maps.Clone(tgt.Metadata)
	if md == nil {
		md = map[string]any{}
	}
	profiles, _ := md[MetaOutletProfiles].(map[string]any)
	profiles = maps.Clone(profiles)
	if profiles == nil {
		profiles = map[string]any{}
	}
	profiles[req.HQOutletID.String()] = profile
	md[MetaOutletProfiles] = profiles
	return tx.Tenant.UpdateOne(tgt).SetMetadata(md).Exec(ctx)
}

func count(ctx context.Context, tx *ent.Tx, query string, args ...any) (int, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	if rows.Next() {
		if err := rows.Scan(&n); err != nil {
			return 0, err
		}
	}
	return n, rows.Err()
}
