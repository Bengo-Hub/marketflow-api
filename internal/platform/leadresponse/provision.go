package leadresponse

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

const (
	// TemplateFlag in a platform template's metadata marks it as the follow-up every tenant inherits
	// until it customises it (cmd/seed sets it on "Instant follow-up").
	TemplateFlag = "default_for_tenants"
	// CopyFlag in a tenant sequence's metadata marks the tenant's customised copy of that template. It
	// obeys the follow-up switch and the "leads after the start only" rule like the template; a sequence
	// the tenant built itself behaves as before.
	CopyFlag = "default_follow_up"
	// TriggerLeadCreated is the trigger of the follow-up sequences.
	TriggerLeadCreated = "lead.created"
)

// IsDefaultCopy reports whether a sequence is a tenant's copy of the default follow-up.
func IsDefaultCopy(s *ent.NurtureSequence) bool {
	if s == nil {
		return false
	}
	v, _ := s.Metadata[CopyFlag].(bool)
	return v
}

// DefaultTemplate is the active platform lead.created template marked TemplateFlag (the oldest
// when several are), or nil when there is none.
func DefaultTemplate(ctx context.Context, db *ent.Client) (*ent.NurtureSequence, error) {
	rows, err := db.NurtureSequence.Query().
		Where(nurturesequence.ScopeEQ("platform"), nurturesequence.TriggerEventEQ(TriggerLeadCreated), nurturesequence.ActiveEQ(true)).
		Order(ent.Asc(nurturesequence.FieldCreatedAt), ent.Asc(nurturesequence.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range rows {
		if v, _ := s.Metadata[TemplateFlag].(bool); v {
			return s, nil
		}
	}
	return nil, nil
}

// IsDefault reports the default follow-up as a tenant uses it: the platform template itself
// (inherited) or a tenant's customised copy of it. Both obey the follow-up switch and the "leads
// after the start only" rule.
func IsDefault(s *ent.NurtureSequence) bool {
	if s == nil {
		return false
	}
	if v, _ := s.Metadata[TemplateFlag].(bool); v && s.Scope == "platform" {
		return true
	}
	return IsDefaultCopy(s)
}

// FollowUpFor is the follow-up a tenant inherits (owner, 2026-12-02: platform templates are
// inherited like shared config, a tenant row exists only once it customises, never a copy): the
// platform template when the tenant has no lead.created sequence of its own, nil otherwise. The
// follow-up switch and the start rule are checked where it is used (lead_enrol.go).
func FollowUpFor(ctx context.Context, db *ent.Client, tenantID uuid.UUID) (*ent.NurtureSequence, error) {
	own, err := db.NurtureSequence.Query().
		Where(nurturesequence.TenantIDEQ(tenantID), nurturesequence.ScopeEQ("tenant"), nurturesequence.TriggerEventEQ(TriggerLeadCreated)).
		Exist(ctx)
	if err != nil || own {
		return nil, err
	}
	return DefaultTemplate(ctx, db)
}

// Customise makes the tenant's own row of the inherited follow-up, with the steps it saved, the
// first time it changes them (copy on write). It is idempotent under a per-tenant advisory lock:
// a tenant that already has its own lead.created sequence gets that one back.
func Customise(ctx context.Context, db *ent.Client, tenantID uuid.UUID, steps []map[string]any) (*ent.NurtureSequence, error) {
	tpl, err := DefaultTemplate(ctx, db)
	if err != nil || tpl == nil {
		return nil, fmt.Errorf("no default follow-up to customise: %w", err)
	}
	tx, err := db.Tx(ctx)
	if err != nil {
		return nil, err
	}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "mf-followup-provision:"+tenantID.String()); err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	existing, err := tx.NurtureSequence.Query().
		Where(nurturesequence.TenantIDEQ(tenantID), nurturesequence.ScopeEQ("tenant"), nurturesequence.TriggerEventEQ(TriggerLeadCreated)).
		Order(ent.Asc(nurturesequence.FieldCreatedAt)).First(ctx)
	if err == nil {
		done = true
		_ = tx.Rollback()
		return existing, nil
	}
	if !ent.IsNotFound(err) {
		return nil, err
	}
	meta := map[string]any{}
	for k, v := range tpl.Metadata {
		meta[k] = v
	}
	delete(meta, TemplateFlag)
	delete(meta, "platform_template")
	meta[CopyFlag] = true
	meta["copied_from"] = tpl.ID.String()
	if steps == nil {
		steps = tpl.Steps
	}
	b := tx.NurtureSequence.Create().
		SetTenantID(tenantID).
		SetScope("tenant").
		SetName(tpl.Name).
		SetTriggerEvent(TriggerLeadCreated).
		SetSteps(steps).
		SetActive(true).
		SetMetadata(meta)
	if tpl.LeadTypeFilter != nil {
		b.SetNillableLeadTypeFilter(tpl.LeadTypeFilter)
	}
	seq, err := b.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("customise follow-up: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	done = true
	// Unwrap: the row was made inside the transaction, so its own client is the committed tx.
	return seq.Unwrap(), nil
}

// StartedAt is when lead response went live, false when it has not been recorded yet (then
// nothing is followed up or reminded about).
func StartedAt(ctx context.Context, db *ent.Client) (time.Time, bool) {
	v := svcconfig.Value(ctx, db, uuid.Nil, KeyStartedAt)
	if v == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// EnsureStartedAt records the start time once (the first worker start or seed run after the
// release) and returns it. Safe from several processes at once.
func EnsureStartedAt(ctx context.Context, db *ent.Client, now time.Time) (time.Time, error) {
	if t, ok := StartedAt(ctx, db); ok {
		return t, nil
	}
	tx, err := db.Tx(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "mf-lead-response-started"); err != nil {
		return time.Time{}, err
	}
	row, err := tx.ServiceConfig.Query().Where(serviceconfig.ConfigKey(KeyStartedAt), serviceconfig.TenantIDIsNil()).First(ctx)
	if err == nil {
		if t, perr := time.Parse(time.RFC3339, row.ConfigValue); perr == nil {
			return t, nil
		}
	} else if !ent.IsNotFound(err) {
		return time.Time{}, err
	}
	at := now.UTC().Truncate(time.Second)
	if row != nil {
		if _, err := tx.ServiceConfig.UpdateOne(row).SetConfigValue(at.Format(time.RFC3339)).Save(ctx); err != nil {
			return time.Time{}, err
		}
	} else if _, err := tx.ServiceConfig.Create().SetConfigKey(KeyStartedAt).SetConfigValue(at.Format(time.RFC3339)).
		SetConfigType("string").
		SetDescription("When lead response went live. Leads created before it are never followed up or reminded about.").
		Save(ctx); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return at, nil
}
