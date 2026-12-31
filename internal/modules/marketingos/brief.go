package marketingos

import (
	"context"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/google/uuid"
)

// BriefMetric is one daily-brief number: yesterday's value and the daily average
// of the seven days before it. marketflow-ai only words the change.
type BriefMetric struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	Baseline float64 `json:"baseline"`
	Unit     string  `json:"unit,omitempty"`
}

// BriefMetrics computes the brief for the tenant-local day before `day`.
// Customers come first: orders, deals won, leads; then the cost side.
// Every query is tenant-scoped, bounded to eight days and uses an index:
// leads(tenant_id, created_at), ad_metrics(tenant_id, date), deals(tenant_id,
// status), scheduled_meetings(tenant_id, scheduled_at) and activities(tenant_id,
// activity_type). Each query carries one aggregate (no unaliased SUM pairs).
func (s *Service) BriefMetrics(ctx context.Context, tenantID uuid.UUID, dayStart time.Time) ([]BriefMetric, error) {
	from := dayStart.AddDate(0, 0, -1) // yesterday 00:00 local
	baseFrom := from.AddDate(0, 0, -7) // the seven days before yesterday

	type window struct{ a, b time.Time }
	yday, base := window{from, dayStart}, window{baseFrom, from}

	countLeads := func(w window, adOnly bool) (int, error) {
		q := s.db.Lead.Query().Where(lead.TenantID(tenantID), lead.CreatedAtGTE(w.a), lead.CreatedAtLT(w.b))
		if adOnly {
			q = q.Where(lead.CampaignIDNotNil())
		}
		return q.Count(ctx)
	}
	countOrders := func(w window) (int, error) {
		return s.db.Activity.Query().Where(activity.TenantID(tenantID), activity.ActivityType("order"),
			activity.PerformedAtGTE(w.a), activity.PerformedAtLT(w.b)).Count(ctx)
	}
	countWon := func(w window) (int, error) {
		return s.db.Deal.Query().Where(deal.TenantID(tenantID), deal.Status("won"),
			deal.WonAtGTE(w.a), deal.WonAtLT(w.b)).Count(ctx)
	}
	sumWon := func(w window) (float64, error) {
		return sumFloat(ctx, s.db.Deal.Query().Where(deal.TenantID(tenantID), deal.Status("won"),
			deal.WonAtGTE(w.a), deal.WonAtLT(w.b)).Aggregate(coalesceSum(deal.FieldValue)))
	}
	countMeetings := func(w window) (int, error) {
		return s.db.ScheduledMeeting.Query().Where(scheduledmeeting.TenantID(tenantID),
			scheduledmeeting.ScheduledAtGTE(w.a), scheduledmeeting.ScheduledAtLT(w.b)).Count(ctx)
	}
	// Ad accounts bill in their own currency, so spend is summed per currency, never across them.
	adSums := func(w window) (map[string]adSum, error) {
		var rows []adSum
		err := s.db.AdMetrics.Query().Where(admetrics.TenantID(tenantID), admetrics.DateGTE(w.a), admetrics.DateLT(w.b)).
			Modify(func(sel *sql.Selector) {
				c := sel.C(admetrics.FieldCurrency)
				sel.Select(c).
					AppendSelectExprAs(sql.Raw("COALESCE(SUM("+sel.C(admetrics.FieldSpend)+"), 0)"), "spend").
					AppendSelectExprAs(sql.Raw("COALESCE(SUM("+sel.C(admetrics.FieldLeads)+"), 0)"), "leads").
					GroupBy(c)
			}).Scan(ctx, &rows)
		out := make(map[string]adSum, len(rows))
		for _, r := range rows {
			out[r.Currency] = r
		}
		return out, err
	}

	var out []BriefMetric
	addCount := func(key, label string, f func(window) (int, error)) error {
		y, err := f(yday)
		if err != nil {
			return err
		}
		b, err := f(base)
		if err != nil {
			return err
		}
		out = append(out, BriefMetric{Key: key, Label: label, Value: float64(y), Baseline: float64(b) / 7})
		return nil
	}
	addSum := func(key, label, unit string, f func(window) (float64, error)) (float64, float64, error) {
		y, err := f(yday)
		if err != nil {
			return 0, 0, err
		}
		b, err := f(base)
		if err != nil {
			return 0, 0, err
		}
		out = append(out, BriefMetric{Key: key, Label: label, Value: y, Baseline: b / 7, Unit: unit})
		return y, b / 7, nil
	}

	if err := addCount("orders", "Orders from CRM contacts", countOrders); err != nil {
		return nil, err
	}
	if err := addCount("deals_won", "Deals won", countWon); err != nil {
		return nil, err
	}
	if _, _, err := addSum("deal_value", "Value of deals won", "KES", sumWon); err != nil {
		return nil, err
	}
	if err := addCount("leads", "New leads", func(w window) (int, error) { return countLeads(w, false) }); err != nil {
		return nil, err
	}
	if err := addCount("ad_leads", "Leads from ads", func(w window) (int, error) { return countLeads(w, true) }); err != nil {
		return nil, err
	}
	if err := addCount("meetings", "Meetings booked", countMeetings); err != nil {
		return nil, err
	}
	adY, err := adSums(yday)
	if err != nil {
		return nil, err
	}
	adB, err := adSums(base)
	if err != nil {
		return nil, err
	}
	out = append(out, adLines(adY, adB)...)
	// Speed to lead (Sprint 23): the median minutes from a lead arriving to its first automated
	// reply (lead.metadata.first_reply_at, written once by the nurture worker). Only shown when
	// yesterday had replies; the baseline is the median of the seven days before, not an average.
	replyY, okY, err := s.medianFirstReplyMinutes(ctx, tenantID, yday.a, yday.b)
	if err != nil {
		return nil, err
	}
	if okY {
		replyB, _, err := s.medianFirstReplyMinutes(ctx, tenantID, base.a, base.b)
		if err != nil {
			return nil, err
		}
		out = append(out, BriefMetric{Key: "first_reply_minutes", Label: "Median time to first reply", Value: replyY, Baseline: replyB, Unit: "min"})
	}
	return out, nil
}

// adSum is what the ads billed in one currency cost and brought over a window.
type adSum struct {
	Currency string  `json:"currency"`
	Spend    float64 `json:"spend"`
	Leads    float64 `json:"leads"`
}

// adLines writes yesterday's ad spend and cost per lead against the seven days before (base holds
// all seven), one pair a currency, KES first. A business without ads gets one line with KES 0.
func adLines(yday, base map[string]adSum) []BriefMetric {
	set := map[string]bool{}
	for c := range yday {
		set[c] = true
	}
	for c := range base {
		set[c] = true
	}
	if len(set) == 0 {
		set["KES"] = true
	}
	curs := make([]string, 0, len(set))
	for c := range set {
		curs = append(curs, c)
	}
	sort.Slice(curs, func(i, j int) bool {
		if (curs[i] == "KES") != (curs[j] == "KES") {
			return curs[i] == "KES"
		}
		return curs[i] < curs[j]
	})
	var out []BriefMetric
	for i, c := range curs {
		suffix := ""
		if i > 0 {
			suffix = "_" + strings.ToLower(c)
		}
		y, b := yday[c], base[c]
		out = append(out, BriefMetric{Key: "ad_spend" + suffix, Label: "Ad spend", Value: y.Spend, Baseline: b.Spend / 7, Unit: c})
		// Cost per lead is computed here, never by a model; only when both windows have leads.
		if y.Leads > 0 && b.Leads > 0 {
			out = append(out, BriefMetric{Key: "cpl" + suffix, Label: "Cost per ad lead", Value: y.Spend / y.Leads, Baseline: b.Spend / b.Leads, Unit: c})
		}
	}
	return out
}

// medianFirstReplyMinutes is the median minutes from created_at to metadata.first_reply_at for
// the tenant's leads created in [from, to). One aggregate over the leads(tenant_id, created_at)
// range; ok is false when no lead in the window has a reply.
func (s *Service) medianFirstReplyMinutes(ctx context.Context, tenantID uuid.UUID, from, to time.Time) (float64, bool, error) {
	var rows []struct {
		V *float64 `json:"v"`
	}
	err := s.db.Lead.Query().
		Where(lead.TenantID(tenantID), lead.CreatedAtGTE(from), lead.CreatedAtLT(to),
			func(sel *sql.Selector) {
				sel.Where(sql.ExprP("jsonb_exists(COALESCE(" + sel.C(lead.FieldMetadata) + ", '{}'::jsonb), 'first_reply_at')"))
			}).
		Aggregate(func(sel *sql.Selector) string {
			return sql.As("percentile_cont(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM (("+
				sel.C(lead.FieldMetadata)+"->>'first_reply_at')::timestamptz - "+sel.C(lead.FieldCreatedAt)+")) / 60.0)", "v")
		}).
		Scan(ctx, &rows)
	if err != nil {
		return 0, false, err
	}
	if len(rows) == 0 || rows[0].V == nil {
		return 0, false, nil
	}
	return *rows[0].V, true, nil
}

// HasActivity reports whether a brief is worth sending: anything moved in the
// eight days it covers.
func HasActivity(metrics []BriefMetric) bool {
	for _, m := range metrics {
		if m.Value != 0 || m.Baseline != 0 {
			return true
		}
	}
	return false
}

// coalesceSum is SUM(field) as "v", zero when no rows match, so the scan never
// meets a NULL and the column always has its own alias.
func coalesceSum(field string) ent.AggregateFunc {
	return func(s *sql.Selector) string {
		return sql.As("COALESCE(SUM("+s.C(field)+"), 0)", "v")
	}
}

func sumFloat(ctx context.Context, sel interface {
	Scan(context.Context, any) error
}) (float64, error) {
	var rows []struct {
		V float64 `json:"v"`
	}
	if err := sel.Scan(ctx, &rows); err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rows[0].V, nil
}
