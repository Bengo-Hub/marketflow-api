package adsetup

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
)

// The Monday summary's Google Ads part (plan section N): what MarketFlow applied in the week,
// what waits for the owner (with Google's estimated impact) and the optimisation score trend.
// The worker's weekly report sends it by email and WhatsApp (internal/worker/weekly_report.go).

// AdsWeek is one business's Google Ads week.
type AdsWeek struct {
	Applied []Change
	Waiting []Change
	Score   *Trend
	// ScoreAccount names the account the score is of (the first active Google Ads account).
	ScoreAccount string
}

// Empty reports a week with nothing to say.
func (w AdsWeek) Empty() bool { return len(w.Applied) == 0 && len(w.Waiting) == 0 && w.Score == nil }

// WeekSummary reads the tenant's Google Ads week [from, to).
func WeekSummary(ctx context.Context, db *ent.Client, tid uuid.UUID, from, to time.Time) (AdsWeek, error) {
	rows, err := db.AuditLog.Query().
		Where(auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(300).All(ctx)
	if err != nil {
		return AdsWeek{}, err
	}
	var w AdsWeek
	for _, c := range groupChanges(changesOf(rows)) {
		at := c.when()
		switch {
		case c.Status == ChangePending:
			w.Waiting = append(w.Waiting, c)
		case (c.Status == ChangeApplied || c.Status == ChangeApproved) && !at.Before(from) && at.Before(to):
			w.Applied = append(w.Applied, c)
		}
	}
	accs, err := db.ConnectedAccount.Query().
		Where(connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ(typeGoogle), connectedaccount.StatusEQ("active")).
		Order(ent.Asc(connectedaccount.FieldCreatedAt)).All(ctx)
	if err == nil {
		for _, a := range accs {
			if t, ok := TrendOf(scoresOf(a).Account); ok {
				w.Score, w.ScoreAccount = &t, a.DisplayName
				break
			}
		}
	}
	return w, nil
}

func changesOf(rows []*ent.AuditLog) []Change {
	out := make([]Change, 0, len(rows))
	for _, r := range rows {
		out = append(out, changeOf(r))
	}
	return out
}

// ScoreLine is the score and its trend in words ("" without a score).
func (w AdsWeek) ScoreLine() string {
	if w.Score == nil {
		return ""
	}
	s := fmt.Sprintf("Google's optimisation score: %.1f%%", w.Score.Latest*100)
	var parts []string
	if w.Score.WeekAgo != nil {
		parts = append(parts, points(w.Score.Latest-*w.Score.WeekAgo)+" on the week")
	}
	if w.Score.MonthAgo != nil {
		parts = append(parts, points(w.Score.Latest-*w.Score.MonthAgo)+" on four weeks")
	}
	if len(parts) > 0 {
		s += " (" + strings.Join(parts, ", ") + ")"
	}
	return s
}

func points(d float64) string {
	p := math.Round(d*1000) / 10
	switch {
	case p > 0:
		return fmt.Sprintf("up %.1f points", p)
	case p < 0:
		return fmt.Sprintf("down %.1f points", -p)
	}
	return "unchanged"
}

// WaitingLine is one waiting change in words, with its impact.
func WaitingLine(c Change) string {
	s := c.Title
	if c.CampaignName != "" {
		s += " (" + c.CampaignName + ")"
	}
	if c.Spend {
		s += ", changes spend"
	}
	if l := ImpactLines(c.Impact); len(l) > 0 {
		s += ": " + strings.Join(l, "; ")
	}
	return s
}

// Lines are the summary as paragraphs for the email; link is the campaigns page.
func (w AdsWeek) Lines(link string) []string {
	if w.Empty() {
		return nil
	}
	lines := []string{"Google Ads, improved by MarketFlow:"}
	if s := w.ScoreLine(); s != "" {
		lines = append(lines, s)
	}
	if n := len(w.Applied); n > 0 {
		lines = append(lines, fmt.Sprintf("Applied this week: %d change%s, each with Undo on the campaign page.", n, map[bool]string{true: "", false: "s"}[n == 1]))
		for i, c := range w.Applied {
			if i == 5 {
				lines = append(lines, fmt.Sprintf("and %d more.", n-5))
				break
			}
			lines = append(lines, "- "+c.Title)
		}
	}
	if n := len(w.Waiting); n > 0 {
		lines = append(lines, fmt.Sprintf("Waiting for you: %d.", n))
		for i, c := range w.Waiting {
			if i == 5 {
				lines = append(lines, fmt.Sprintf("and %d more.", n-5))
				break
			}
			lines = append(lines, "- "+WaitingLine(c))
		}
		lines = append(lines, "Approve or dismiss them on the campaign page: "+link)
	}
	return lines
}
