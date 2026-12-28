package worker

import (
	"context"
	"fmt"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
)

// Nurture enrolment is keyed by lead and funnel (owner, 2026-11-24). One person is one lead, so a
// person who comes back through another funnel is not a new lead; that funnel can still enrol
// them, while the same funnel never enrols them twice. A sequence may name its funnel in
// metadata.funnel_id; such a sequence wins for leads from that funnel, and a sequence without one
// serves everyone else.

// enrolmentFunnelKey is the enrolment metadata key holding the funnel the enrolment came from
// ("" for a lead that came through no funnel).
const enrolmentFunnelKey = "funnel_key"

func funnelKey(ev leadCreated) string {
	if ev.FunnelID == uuid.Nil {
		return ""
	}
	return ev.FunnelID.String()
}

// pickSequence returns the sequence for this lead: one tied to its funnel first, else one tied to
// no funnel. Lead type filters apply to both.
func pickSequence(seqs []*ent.NurtureSequence, leadType, key string) *ent.NurtureSequence {
	typeOK := func(s *ent.NurtureSequence) bool {
		return s.LeadTypeFilter == nil || *s.LeadTypeFilter == "" || *s.LeadTypeFilter == leadType
	}
	seqFunnel := func(s *ent.NurtureSequence) string {
		v, _ := s.Metadata["funnel_id"].(string)
		return v
	}
	if key != "" {
		for _, s := range seqs {
			if typeOK(s) && seqFunnel(s) == key {
				return s
			}
		}
	}
	for _, s := range seqs {
		if typeOK(s) && seqFunnel(s) == "" {
			return s
		}
	}
	return nil
}

// enrolLead enrols a lead in the tenant's matching lead.created sequence. resubmitted is true for
// a known person's new submission: it enrols only when no enrolment exists for this lead and
// funnel yet.
func enrolLead(ctx context.Context, db *ent.Client, logger *zap.Logger, kick func(), ev leadCreated, resubmitted bool) error {
	_, err := enrolLeadWith(ctx, db, logger, kick, ev, resubmitted, false)
	return err
}

// enrolLeadWith is enrolLead; existing lets the default follow-up enrol a lead from before lead
// response went live (the platform owner's backlog run, FollowUpBacklog). It reports whether an
// enrolment was made.
func enrolLeadWith(ctx context.Context, db *ent.Client, logger *zap.Logger, kick func(), ev leadCreated, resubmitted, existing bool) (bool, error) {
	// Only the tenant's own sequences. Platform templates (scope platform) live under the platform
	// tenant's id and are offered to every tenant to copy.
	seqs, err := db.NurtureSequence.Query().Where(
		nurturesequence.TenantIDEQ(ev.TenantID),
		nurturesequence.ScopeEQ("tenant"),
		nurturesequence.TriggerEventEQ("lead.created"),
		nurturesequence.ActiveEQ(true),
	).Order(ent.Asc(nurturesequence.FieldCreatedAt), ent.Asc(nurturesequence.FieldID)).All(ctx)
	if err != nil {
		return false, fmt.Errorf("query sequences: %w", err)
	}
	key := funnelKey(ev)
	chosen := pickSequence(seqs, ev.LeadType, key)
	if chosen == nil && len(seqs) == 0 {
		// A tenant without a follow-up of its own inherits the platform's default one (owner,
		// 2026-12-02: platform templates are inherited like shared config, never copied).
		seq, err := leadresponse.FollowUpFor(ctx, db, ev.TenantID)
		if err != nil {
			logger.Warn("default follow-up not read", zap.String("tenant", ev.TenantID.String()), zap.Error(err))
		} else if seq != nil {
			chosen = pickSequence([]*ent.NurtureSequence{seq}, ev.LeadType, key)
		}
	}
	if chosen == nil {
		logger.Debug("no matching nurture sequence", zap.String("tenant", ev.TenantID.String()), zap.String("lead_type", ev.LeadType))
		return false, nil
	}
	if leadresponse.IsDefault(chosen) {
		if ok, err := defaultFollowUpApplies(ctx, db, ev.TenantID, ev.LeadID, existing); err != nil || !ok {
			return false, err
		}
	}

	trigger := leads.LeadCreatedTopic
	if resubmitted {
		trigger = leads.LeadResubmittedTopic
	}
	enrollment, err := enrolOnce(ctx, db, ev, chosen.ID, key, trigger)
	if err != nil || enrollment == nil {
		return false, err
	}
	enrolled(ctx, db, kick, chosen.ID)
	logger.Info("lead auto-enrolled",
		zap.String("tenant", ev.TenantID.String()), zap.String("lead", ev.LeadID.String()),
		zap.String("sequence", chosen.ID.String()), zap.String("enrollment", enrollment.ID.String()),
		zap.Bool("resubmitted", resubmitted), zap.Bool("backlog", existing))
	return true, nil
}

// enrolled counts one enrolment on its sequence (best effort) and has the scheduler look now.
func enrolled(ctx context.Context, db *ent.Client, kick func(), seqID uuid.UUID) {
	_, _ = db.NurtureSequence.UpdateOneID(seqID).AddTotalEnrolled(1).Save(ctx)
	if kick != nil {
		kick()
	}
}

// QualifiedTrigger is the sequence trigger for a lead whose score reached leads.QualifiedScore.
const QualifiedTrigger = "lead.qualified"

// enrolQualified enrols a qualified lead in the tenant's own matching active sequence, once. It is
// opt-in: a tenant without such a sequence sends nothing. A lead that has since become a customer or
// was lost is left alone.
func enrolQualified(ctx context.Context, db *ent.Client, logger *zap.Logger, kick func(), l *ent.Lead) error {
	if l.Status == "converted" || l.Status == "lost" {
		return nil
	}
	seqs, err := db.NurtureSequence.Query().Where(
		nurturesequence.TenantIDEQ(l.TenantID),
		nurturesequence.ScopeEQ("tenant"),
		nurturesequence.TriggerEventEQ(QualifiedTrigger),
		nurturesequence.ActiveEQ(true),
	).Order(ent.Asc(nurturesequence.FieldCreatedAt), ent.Asc(nurturesequence.FieldID)).All(ctx)
	if err != nil {
		return fmt.Errorf("query qualified sequences: %w", err)
	}
	ev := leadCreated{TenantID: l.TenantID, LeadID: l.ID, LeadType: l.LeadType, Source: l.Source}
	if l.FunnelID != nil {
		ev.FunnelID = *l.FunnelID
	}
	key := funnelKey(ev)
	chosen := pickSequence(seqs, ev.LeadType, key)
	if chosen == nil {
		return nil
	}
	enrollment, err := enrolOnce(ctx, db, ev, chosen.ID, key, leads.LeadQualifiedTopic)
	if err != nil || enrollment == nil {
		return err
	}
	enrolled(ctx, db, kick, chosen.ID)
	logger.Info("qualified lead enrolled", zap.String("tenant", l.TenantID.String()), zap.String("lead", l.ID.String()),
		zap.String("sequence", chosen.ID.String()), zap.String("enrollment", enrollment.ID.String()))
	return nil
}

// enrolOnce checks for an enrolment and makes one inside a transaction that holds an advisory
// lock on the lead, so the check and the insert cannot interleave. A Meta form that arrived twice
// (webhook plus the form poll, 2026-12) ran two lead.created handlers about 2 seconds apart, and
// both passed the check before either insert landed. A lead.resubmitted for the same lead takes
// the same lock. It answers nil when the lead is already enrolled. trigger is the event that enrols.
func enrolOnce(ctx context.Context, db *ent.Client, ev leadCreated, seqID uuid.UUID, key, trigger string) (enrollment *ent.NurtureEnrollment, err error) {
	resubmitted := trigger == leads.LeadResubmittedTopic
	tx, err := db.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin enrolment: %w", err)
	}
	defer func() {
		if err != nil || enrollment == nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "nurture-enrol:"+ev.LeadID.String()); err != nil {
		return nil, fmt.Errorf("lock enrolment: %w", err)
	}
	c := tx.Client()
	mine := c.NurtureEnrollment.Query().Where(nurtureenrollment.TenantIDEQ(ev.TenantID), nurtureenrollment.LeadIDEQ(ev.LeadID))
	// A redelivered lead.created must not enrol the lead twice in its sequence; a repeat
	// submission must not start a sequence the lead is still in.
	sameSeq := mine.Clone().Where(nurtureenrollment.SequenceIDEQ(seqID))
	if resubmitted {
		sameSeq = sameSeq.Where(nurtureenrollment.StatusEQ("active"))
	}
	already, err := sameSeq.Exist(ctx)
	if err != nil || already {
		return nil, err
	}
	if resubmitted {
		done, err := enrolledForFunnel(ctx, c, mine, ev, key)
		if err != nil || done {
			return nil, err
		}
	}

	enrollment, err = c.NurtureEnrollment.Create().
		SetTenantID(ev.TenantID).
		SetSequenceID(seqID).
		SetLeadID(ev.LeadID).
		SetCurrentStep(0).
		SetStatus("active").
		SetNextStepAt(time.Now().UTC()). // fire first step ASAP
		SetMetadata(map[string]any{"source": ev.Source, "auto_enrolled": true, enrolmentFunnelKey: key, "trigger": trigger}).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create enrollment: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit enrollment: %w", err)
	}
	return enrollment, nil
}

// defaultFollowUpApplies reports whether the tenant's copy of the default follow-up may enrol
// this lead: the tenant has the follow-up switched on (its override, else the platform default)
// and the lead arrived after lead response went live, so existing leads are never messaged.
// existing lifts the date rule only, for the platform owner's backlog run (FollowUpBacklog).
func defaultFollowUpApplies(ctx context.Context, db *ent.Client, tenantID, leadID uuid.UUID, existing bool) (bool, error) {
	t, err := db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return false, err
	}
	if s, _ := leadresponse.Load(ctx, db, t); !s.FollowUp {
		return false, nil
	}
	if existing {
		return true, nil
	}
	started, ok := leadresponse.StartedAt(ctx, db)
	if !ok {
		return false, nil
	}
	l, err := db.Lead.Get(ctx, leadID)
	if err != nil {
		return false, nil
	}
	return !l.CreatedAt.Before(started), nil
}

// enrolledForFunnel reports whether the lead already has an enrolment for this funnel. Enrolments
// made before funnel keys were recorded count as the lead's own first funnel.
func enrolledForFunnel(ctx context.Context, db *ent.Client, mine *ent.NurtureEnrollmentQuery, ev leadCreated, key string) (bool, error) {
	keyed, err := mine.Clone().Where(func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("COALESCE(" + s.C(nurtureenrollment.FieldMetadata) + "->>'" + enrolmentFunnelKey + "', '') = ").Arg(key)
			b.WriteString(" AND jsonb_exists(COALESCE(" + s.C(nurtureenrollment.FieldMetadata) + ", '{}'::jsonb), '" + enrolmentFunnelKey + "')")
		}))
	}).Exist(ctx)
	if err != nil || keyed {
		return keyed, err
	}
	l, err := db.Lead.Get(ctx, ev.LeadID)
	if err != nil {
		return false, nil
	}
	origin := ""
	if l.FunnelID != nil {
		origin = l.FunnelID.String()
	}
	if origin != key {
		return false, nil
	}
	return mine.Clone().Where(func(s *entsql.Selector) {
		s.Where(entsql.ExprP("NOT jsonb_exists(COALESCE(" + s.C(nurtureenrollment.FieldMetadata) + ", '{}'::jsonb), '" + enrolmentFunnelKey + "')"))
	}).Exist(ctx)
}

// LeadResubmittedHandler enrols a known person who came back through a funnel that has not
// enrolled them yet (lead.resubmitted). lead.created consumers (alerts, conversions, scoring)
// see each person once.
type LeadResubmittedHandler struct {
	db     *ent.Client
	logger *zap.Logger
	kick   func()
}

func (h *LeadResubmittedHandler) Subject() string { return leads.LeadResubmittedTopic }
func (h *LeadResubmittedHandler) Durable() string { return "marketflow-worker-lead-resubmitted" }

func (h *LeadResubmittedHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	ev, err := decodeLeadResubmitted(msg.Data())
	if err != nil {
		return dropPoison(h.logger, msg, "decode lead.resubmitted", err)
	}
	if h.db == nil {
		return nil
	}
	return enrolLead(ctx, h.db, h.logger, h.kick, ev, true)
}
