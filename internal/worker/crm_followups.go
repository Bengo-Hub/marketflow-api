package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/ent/task"
	"github.com/bengobox/marketflow-api/internal/modules/tasks"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Config keys of the follow-up tasks (platform row, tenant row over it).
const (
	KeyFollowUps        = "crm.follow_ups"             // on (default) or off
	KeyFollowUpLeadDays = "crm.follow_ups.lead_days"   // default 7
	KeyFollowUpDealDays = "crm.follow_ups.deal_days"   // default 14
	KeyFollowUpPerDay   = "crm.follow_ups.max_per_day" // default 10
)

const (
	// followUpsFrom is the tenant-local time the day's tasks are made from, before work starts.
	followUpsFrom = 6 * time.Hour
	// followUpsOldest leaves records nobody touched for longer to the re-engagement sequence, so a
	// business that starts using its CRM again is not handed its whole history as tasks.
	followUpsOldest = 90 * 24 * time.Hour
)

// CRMFollowUps makes a task for each open deal and each open lead that nobody has touched for some
// days, so none goes cold unseen: deals first, then the leads most likely to buy, a few a day. The
// task goes to the owner of the record, with a message ready to send (crm_followup_message.go).
// Nothing is sent to the customer, and a record that has an open task, or got one within those
// days, is left alone.
type CRMFollowUps struct {
	db     *ent.Client
	tasks  *tasks.Service
	writer *fieldsuggest.Client
	every  time.Duration
	claim  claimFn
	nowFn  func() time.Time
	logger *zap.Logger
	// writing is set per tenant and writerDown per tick; the job runs on one goroutine.
	writing, writerDown bool
}

// NewCRMFollowUps builds the job, claiming each tenant's day through sharedcache.
func NewCRMFollowUps(db *ent.Client, logger *zap.Logger) *CRMFollowUps {
	lg := logger.Named("crm-follow-ups")
	return &CRMFollowUps{db: db, tasks: tasks.NewService(db, lg), every: 30 * time.Minute,
		claim: sharedcache.ClaimOnce, nowFn: time.Now, logger: lg}
}

// Run ticks until ctx ends.
func (j *CRMFollowUps) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := j.tick(ctx); err != nil && ctx.Err() == nil {
				j.logger.Warn("follow-up tasks: tenant scan failed", zap.Error(err))
			}
		}
	}
}

func (j *CRMFollowUps) tick(ctx context.Context) error {
	j.writerDown = false
	return forEachCRMTenant(ctx, j.db, func(t *ent.Tenant) {
		n, err := j.forTenant(ctx, t)
		if err != nil {
			j.logger.Warn("follow-up tasks stopped", zap.String("tenant", t.ID.String()), zap.Int("made", n), zap.Error(err))
		} else if n > 0 {
			j.logger.Info("follow-up tasks made", zap.String("tenant", t.ID.String()), zap.Int("tasks", n))
		}
	})
}

// forTenant makes the tenant's tasks once per local day and returns how many.
func (j *CRMFollowUps) forTenant(ctx context.Context, t *ent.Tenant) (int, error) {
	now := j.nowFn().In(zoneOf(t))
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if now.Sub(day) < followUpsFrom {
		return 0, nil
	}
	// The claim comes before the work: a failure leaves the rest to tomorrow, and the same records
	// are still quiet then.
	if !j.claim(ctx, "marketflow:crm-follow-ups:"+t.ID.String()+":"+day.Format("2006-01-02"), 36*time.Hour) {
		return 0, nil
	}
	if strings.EqualFold(svcconfig.Value(ctx, j.db, t.ID, KeyFollowUps), "off") {
		return 0, nil
	}
	j.writing = !j.writerDown && j.writes(ctx, t.ID)
	room := svcconfig.Int(ctx, j.db, t.ID, KeyFollowUpPerDay, 10, 1, 100)
	made, err := j.deals(ctx, t.ID, now, svcconfig.Int(ctx, j.db, t.ID, KeyFollowUpDealDays, 14, 1, 90), room)
	if err != nil || made >= room {
		return made, err
	}
	n, err := j.leads(ctx, t.ID, now, svcconfig.Int(ctx, j.db, t.ID, KeyFollowUpLeadDays, 7, 1, 90), room-made)
	return made + n, err
}

func (j *CRMFollowUps) deals(ctx context.Context, tenantID uuid.UUID, now time.Time, days, limit int) (int, error) {
	since := now.AddDate(0, 0, -days)
	rows, err := j.db.Deal.Query().
		Where(deal.TenantID(tenantID), deal.StatusEQ("open"), deal.UpdatedAtLT(since), deal.UpdatedAtGT(now.Add(-followUpsOldest)),
			predicate.Deal(untouched("deal", tenantID, since))).
		Order(deal.ByValue(entsql.OrderDesc(), entsql.OrderNullsLast()), ent.Asc(deal.FieldUpdatedAt)).
		Limit(limit).All(ctx)
	if err != nil {
		return 0, fmt.Errorf("quiet deals: %w", err)
	}
	for i, d := range rows {
		why := fmt.Sprintf("Nothing has happened on this deal for %d days.", daysSince(now, d.UpdatedAt))
		if d.Value != nil && *d.Value > 0 {
			why += fmt.Sprintf(" It is worth %s %.0f.", d.Currency, *d.Value)
		}
		why = withMessage(why, j.message(ctx, tenantID, func() map[string]string { return j.dealForm(ctx, d) }))
		if err := j.make(ctx, tenantID, "deal", d.ID, d.OwnerUserID, "Follow up on the deal "+d.Title, why, "high", now); err != nil {
			return i, err
		}
	}
	return len(rows), nil
}

func (j *CRMFollowUps) leads(ctx context.Context, tenantID uuid.UUID, now time.Time, days, limit int) (int, error) {
	since := now.AddDate(0, 0, -days)
	rows, err := j.db.Lead.Query().
		Where(lead.TenantID(tenantID), lead.StatusIn("new", "contacted", "qualified"), lead.UpdatedAtLT(since),
			lead.UpdatedAtGT(now.Add(-followUpsOldest)), predicate.Lead(untouched("lead", tenantID, since)),
			predicate.Lead(noOpenDeal(tenantID))).
		Order(ent.Desc(lead.FieldScore), ent.Asc(lead.FieldUpdatedAt)).
		Limit(limit).All(ctx)
	if err != nil {
		return 0, fmt.Errorf("quiet leads: %w", err)
	}
	for i, l := range rows {
		why := fmt.Sprintf("No contact for %d days. Status: %s, score %d.", daysSince(now, l.UpdatedAt), l.Status, l.Score)
		if l.Interest != nil && *l.Interest != "" {
			why += " Asked about: " + strings.ReplaceAll(*l.Interest, "_", " ") + "."
		}
		why = withMessage(why, j.message(ctx, tenantID, func() map[string]string { return j.leadForm(ctx, l) }))
		priority := "normal"
		if l.Status == "qualified" {
			priority = "high"
		}
		if err := j.make(ctx, tenantID, "lead", l.ID, l.OwnerUserID, "Follow up with "+leadLabel(l), why, priority, now); err != nil {
			return i, err
		}
	}
	return len(rows), nil
}

func (j *CRMFollowUps) make(ctx context.Context, tenantID uuid.UUID, kind string, id uuid.UUID, owner *uuid.UUID, title, why, priority string, now time.Time) error {
	due := now.Add(24 * time.Hour)
	_, err := j.tasks.Create(ctx, tasks.CreateInput{TenantID: tenantID, EntityType: kind, EntityID: id,
		Title: truncateStr(title, 200), Description: &why, DueAt: &due, Priority: priority, AssignedToUserID: owner})
	return err
}

// leadLabel is how a person recognises the lead in a task list.
func leadLabel(l *ent.Lead) string {
	var parts []string
	for _, s := range []*string{l.FirstName, l.LastName} {
		if s != nil && strings.TrimSpace(*s) != "" {
			parts = append(parts, strings.TrimSpace(*s))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	for _, s := range []*string{l.Phone, l.Email} {
		if s != nil && *s != "" {
			return *s
		}
	}
	return "a lead"
}

func daysSince(now, then time.Time) int { return int(now.Sub(then).Hours() / 24) }

// untouched keeps records with no activity since then, no open task and no task made since then.
func untouched(kind string, tenantID uuid.UUID, since time.Time) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		a, t := entsql.Table(activity.Table), entsql.Table(task.Table)
		s.Where(entsql.And(
			entsql.NotExists(entsql.Select(a.C(activity.FieldID)).From(a).Where(entsql.And(
				entsql.EQ(a.C(activity.FieldTenantID), tenantID),
				entsql.EQ(a.C(activity.FieldEntityType), kind),
				entsql.ColumnsEQ(a.C(activity.FieldEntityID), s.C("id")),
				entsql.GTE(a.C(activity.FieldPerformedAt), since),
			))),
			entsql.NotExists(entsql.Select(t.C(task.FieldID)).From(t).Where(entsql.And(
				entsql.EQ(t.C(task.FieldTenantID), tenantID),
				entsql.EQ(t.C(task.FieldEntityType), kind),
				entsql.ColumnsEQ(t.C(task.FieldEntityID), s.C("id")),
				entsql.Or(entsql.NEQ(t.C(task.FieldStatus), "done"), entsql.GTE(t.C(task.FieldCreatedAt), since)),
			))),
		))
	}
}

// noOpenDeal keeps leads without an open deal: the deal gets the task then, not both.
func noOpenDeal(tenantID uuid.UUID) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		d := entsql.Table(deal.Table)
		s.Where(entsql.NotExists(entsql.Select(d.C(deal.FieldID)).From(d).Where(entsql.And(
			entsql.EQ(d.C(deal.FieldTenantID), tenantID),
			entsql.EQ(d.C(deal.FieldStatus), "open"),
			entsql.ColumnsEQ(d.C(deal.FieldLeadID), s.C(lead.FieldID)),
		))))
	}
}
