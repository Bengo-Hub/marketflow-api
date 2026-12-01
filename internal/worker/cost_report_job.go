package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/admin"
)

// MonthlyCostReport sends last month's cost and margin report to the platform owner once, early
// in each month (Sprint 15: a monthly run that reports realised margin and flags anything under
// the margin floor). It reuses the platform cost report (admin.CostReportHandler.Build) and the
// platform alert (Slack and email). One pod sends it (claim); a failed build is logged and tried
// again on the next tick, at most once every few hours, never in a loop.
type MonthlyCostReport struct {
	report *admin.CostReportHandler
	claim  func(ctx context.Context, key string, ttl time.Duration) bool
	alert  *PlatformAlert
	logger *zap.Logger
	nowFn  func() time.Time
	every  time.Duration
	// sent remembers the month this pod already reported, so a failed claim is not retried.
	sent string
}

// costReportFlagLimit bounds the flagged lines listed per section.
const costReportFlagLimit = 10

// NewMonthlyCostReport builds the job; every is how often it checks (default 6 hours).
func NewMonthlyCostReport(report *admin.CostReportHandler, claim func(ctx context.Context, key string, ttl time.Duration) bool,
	alert *PlatformAlert, logger *zap.Logger) *MonthlyCostReport {
	return &MonthlyCostReport{report: report, claim: claim, alert: alert, logger: logger.Named("cost-report"),
		nowFn: time.Now, every: 6 * time.Hour}
}

// Run checks every few hours until ctx ends.
func (j *MonthlyCostReport) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		j.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (j *MonthlyCostReport) tick(ctx context.Context) {
	label := j.nowFn().UTC().AddDate(0, -1, 0).Format("2006-01")
	if j.sent == label {
		return
	}
	rep, err := j.build(ctx, label)
	if err != nil {
		// Built before the claim, so a database hiccup is retried on the next tick.
		j.logger.Error("monthly cost report not built; trying again later", zap.String("month", label), zap.Error(err))
		return
	}
	// One report per month across pods; the claim outlives the month.
	if j.claim != nil && !j.claim(ctx, "mf:cost-report:"+label, 40*24*time.Hour) {
		j.sent = label
		return
	}
	subject, text := costReportMessage(rep)
	j.alert.Send(ctx, subject, text, "cost_report", "cost-report-"+label)
	j.sent = label
	j.logger.Info("monthly cost report sent", zap.String("month", label))
}

func (j *MonthlyCostReport) build(ctx context.Context, label string) (admin.CostReport, error) {
	m, start, end, err := j.report.MonthRange(label)
	if err != nil {
		return admin.CostReport{}, err
	}
	return j.report.Build(ctx, m, start, end, 1, 50)
}

// costReportMessage is the report in short: the month's margin, credits and media cost, then
// every feature, route and tenant under the margin floor (or with cost and no revenue).
func costReportMessage(r admin.CostReport) (string, string) {
	margin := "no revenue"
	if r.Totals.Margin != nil {
		margin = fmt.Sprintf("%.0f%%", *r.Totals.Margin*100)
	}
	subject := fmt.Sprintf("MarketFlow cost report %s: margin %s", r.Month, margin)
	var b strings.Builder
	fmt.Fprintf(&b, "MarketFlow cost and margin, %s (floor %.0f%%, USD at KES %.2f from %s).\n", r.Month, r.MarginFloor*100, r.FXKESPerUSD, r.FXSource)
	fmt.Fprintf(&b, "Credits used: %d (KES %.0f). Media cost: USD %.2f (KES %.0f). Margin: %s.\n",
		r.Totals.CreditsCharged, r.Totals.CreditsKES, r.Totals.MediaCostUSD, r.Totals.MediaCostKES, margin)
	flag := func(key string, below bool, m *float64, costKES float64, into *[]string) {
		if !below || len(*into) >= costReportFlagLimit {
			return
		}
		ms := "no revenue"
		if m != nil {
			ms = fmt.Sprintf("%.0f%%", *m*100)
		}
		*into = append(*into, fmt.Sprintf("  %s: margin %s, cost KES %.0f", key, ms, costKES))
	}
	var features, routes, tenants []string
	for _, l := range r.ByFeature {
		flag(l.Key, l.BelowFloor, l.Margin, l.MediaCostKES, &features)
	}
	for _, l := range r.ByRoute {
		flag(l.Key, l.BelowFloor, l.Margin, l.MediaCostKES, &routes)
	}
	for _, l := range r.Tenants {
		flag(l.Name, l.BelowFloor, l.Margin, l.MediaCostKES, &tenants)
	}
	for _, s := range []struct {
		title string
		lines []string
	}{{"Features", features}, {"Routes", routes}, {"Businesses", tenants}} {
		if len(s.lines) > 0 {
			b.WriteString(s.title + " under the floor:\n" + strings.Join(s.lines, "\n") + "\n")
		}
	}
	b.WriteString("The full report is on Platform, Costs.")
	return subject, b.String()
}
