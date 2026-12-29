package marketingos

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Change is one figure for the period and for the same number of days before it.
type Change struct {
	Now    int `json:"now"`
	Before int `json:"before"`
}

// SourceChange is the leads of one source.
type SourceChange struct {
	Source string `json:"source"`
	Change
}

// Results are what a business's marketing brought in, for the team's analyst (marketflow-ai
// get_results): counts only, no person's details. Money and cost per lead come from
// custom_agents.CampaignInsights.
type Results struct {
	Days     int            `json:"days"`
	Since    string         `json:"since"`
	Leads    Change         `json:"leads"`
	BySource []SourceChange `json:"leads_by_source,omitempty"`
	// ByStatus is where the period's leads stand now.
	ByStatus          map[string]int `json:"leads_by_status,omitempty"`
	Converted         Change         `json:"leads_converted"`
	DealsWon          Change         `json:"deals_won"`
	DealsOpen         int            `json:"deals_open"`
	Orders            Change         `json:"orders_from_contacts"`
	Meetings          Change         `json:"meetings_booked"`
	Posts             Change         `json:"posts_published"`
	FirstReplyMinutes *float64       `json:"median_minutes_to_first_reply,omitempty"`
	// Connected are the kinds of accounts that are connected and working.
	Connected []string `json:"connected_accounts"`
}

// maxResultDays bounds the period; maxResultSources the sources listed, most leads first.
const (
	maxResultDays    = 90
	maxResultSources = 12
)

// calendarKind names a linked Google Calendar among the connected accounts.
const calendarKind = "google_calendar"

// Results reads the figures of the last days up to now. Every query is tenant scoped, bounded to
// twice the period and served by the same indexes as BriefMetrics.
func (s *Service) Results(ctx context.Context, tenantID uuid.UUID, days int, now time.Time) (Results, error) {
	from := now.AddDate(0, 0, -days)
	before := from.AddDate(0, 0, -days)
	out := Results{Days: days, Since: from.UTC().Format("2006-01-02"), ByStatus: map[string]int{}, Connected: []string{}}

	leadsIn := func(a, b time.Time) *ent.LeadQuery {
		return s.db.Lead.Query().Where(lead.TenantID(tenantID), lead.CreatedAtGTE(a), lead.CreatedAtLT(b))
	}
	type group struct {
		Source string `json:"source"`
		Status string `json:"status"`
		N      int    `json:"n"`
	}
	bySource := map[string]*SourceChange{}
	source := func(k string) *SourceChange {
		if bySource[k] == nil {
			bySource[k] = &SourceChange{Source: k}
		}
		return bySource[k]
	}
	var rows []group
	if err := leadsIn(from, now).GroupBy(lead.FieldSource, lead.FieldStatus).Aggregate(ent.As(ent.Count(), "n")).Scan(ctx, &rows); err != nil {
		return out, err
	}
	for _, r := range rows {
		out.Leads.Now += r.N
		source(r.Source).Now += r.N
		out.ByStatus[r.Status] += r.N
	}
	rows = nil
	if err := leadsIn(before, from).GroupBy(lead.FieldSource).Aggregate(ent.As(ent.Count(), "n")).Scan(ctx, &rows); err != nil {
		return out, err
	}
	for _, r := range rows {
		out.Leads.Before += r.N
		source(r.Source).Before += r.N
	}
	for _, c := range bySource {
		out.BySource = append(out.BySource, *c)
	}
	sort.Slice(out.BySource, func(i, j int) bool {
		a, b := out.BySource[i], out.BySource[j]
		if a.Now+a.Before != b.Now+b.Before {
			return a.Now+a.Before > b.Now+b.Before
		}
		return a.Source < b.Source
	})
	if len(out.BySource) > maxResultSources {
		out.BySource = out.BySource[:maxResultSources]
	}

	for _, c := range []struct {
		into  *Change
		count func(a, b time.Time) (int, error)
	}{
		{&out.Converted, func(a, b time.Time) (int, error) {
			return s.db.Lead.Query().Where(lead.TenantID(tenantID), lead.ConvertedAtGTE(a), lead.ConvertedAtLT(b)).Count(ctx)
		}},
		{&out.DealsWon, func(a, b time.Time) (int, error) {
			return s.db.Deal.Query().Where(deal.TenantID(tenantID), deal.Status("won"), deal.WonAtGTE(a), deal.WonAtLT(b)).Count(ctx)
		}},
		{&out.Orders, func(a, b time.Time) (int, error) {
			return s.db.Activity.Query().Where(activity.TenantID(tenantID), activity.ActivityType("order"),
				activity.PerformedAtGTE(a), activity.PerformedAtLT(b)).Count(ctx)
		}},
		{&out.Meetings, func(a, b time.Time) (int, error) {
			return s.db.ScheduledMeeting.Query().Where(scheduledmeeting.TenantID(tenantID),
				scheduledmeeting.ScheduledAtGTE(a), scheduledmeeting.ScheduledAtLT(b)).Count(ctx)
		}},
		{&out.Posts, func(a, b time.Time) (int, error) {
			return s.db.PublishJob.Query().Where(publishjob.TenantID(tenantID), publishjob.Status("published"), publishjob.Kind("organic"),
				publishjob.ScheduledAtGTE(a), publishjob.ScheduledAtLT(b)).Count(ctx)
		}},
	} {
		var err error
		if c.into.Now, err = c.count(from, now); err != nil {
			return out, err
		}
		if c.into.Before, err = c.count(before, from); err != nil {
			return out, err
		}
	}

	var err error
	if out.DealsOpen, err = s.db.Deal.Query().Where(deal.TenantID(tenantID), deal.Status("open")).Count(ctx); err != nil {
		return out, err
	}
	minutes, ok, err := s.medianFirstReplyMinutes(ctx, tenantID, from, now)
	if err != nil {
		return out, err
	}
	if ok {
		out.FirstReplyMinutes = &minutes
	}
	kinds, err := s.db.ConnectedAccount.Query().Where(connectedaccount.TenantID(tenantID), connectedaccount.Status("active")).
		Unique(true).Order(ent.Asc(connectedaccount.FieldAccountType)).Select(connectedaccount.FieldAccountType).Strings(ctx)
	if err != nil {
		return out, err
	}
	out.Connected = append(out.Connected, kinds...)
	// A linked Google Calendar is kept with the business's own settings (integrations/gcal).
	calendar, err := s.db.ProviderSetting.Query().Where(providersetting.TenantID(tenantID.String()),
		providersetting.ProviderType(calendarKind), providersetting.ProviderName("oauth"),
		providersetting.Key("refresh_token"), providersetting.ValueNEQ("")).Exist(ctx)
	if calendar {
		out.Connected = append(out.Connected, calendarKind)
	}
	return out, err
}

// InternalResults handles GET /api/v1/internal/os/results?tenant_id=&days= (service key only).
func (h *Handler) InternalResults(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(r.URL.Query().Get("tenant_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "tenant_id must be a UUID", nil)
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days < 1 || days > maxResultDays {
		days = 7
	}
	out, err := h.svc.Results(r.Context(), tid, days, time.Now())
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, out)
}
