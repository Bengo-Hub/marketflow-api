package worker

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
)

// briefRoles receive the daily brief.
var briefRoles = []string{"marketflow_admin", "fbo_owner"}

// DailyBriefOptOutKey in Tenant.metadata switches the brief off when false
// (set through PUT /tenant/os-settings).
const DailyBriefOptOutKey = marketingos.DailyBriefKey

// briefSendAfter is the tenant-local time the brief goes out from.
const briefSendAfter = 6*time.Hour + 30*time.Minute

const (
	// briefWordsTimeout sits above marketflow-ai's own cap on the wording call (about 20s), so a
	// slow answer that is still coming is not cut off early.
	briefWordsTimeout = 25 * time.Second
	// briefWordsBackoff is how long the wording call is skipped after it fails.
	briefWordsBackoff = 10 * time.Minute
)

// DailyBrief emails each tenant's admins a one-page morning brief: customers
// first (orders, deals won, leads), then spend and cost per lead, yesterday
// against the 7-day average. Numbers are computed here; marketflow-ai only picks
// the three changes that matter and words them. One brief per tenant per local
// day, fleet-wide (ClaimOnce on the tenant and date).
type DailyBrief struct {
	db         *ent.Client
	svc        *marketingos.Service
	notif      *notifications.Client
	aiURL      string
	serviceKey string
	portalURL  string
	hc         *http.Client
	every      time.Duration
	logger     *zap.Logger
	nowFn      func() time.Time
	claim      func(ctx context.Context, key string, ttl time.Duration) bool

	// aiDownUntil skips the wording call after a failure, so when marketflow-ai is down or slow
	// the remaining tenants get their numbers-only brief at once instead of each waiting out
	// the client timeout.
	aiMu        sync.Mutex
	aiDownUntil time.Time

	// rdb and wa send the brief on WhatsApp too (daily_brief_whatsapp.go); nil keeps it email only.
	rdb *redis.Client
	wa  *creative.PlatformWhatsApp
}

// NewDailyBrief builds the job.
func NewDailyBrief(db *ent.Client, svc *marketingos.Service, notif *notifications.Client, aiURL, serviceKey, portalURL string, logger *zap.Logger) *DailyBrief {
	return &DailyBrief{db: db, svc: svc, notif: notif, aiURL: strings.TrimSuffix(aiURL, "/"), serviceKey: serviceKey,
		portalURL: strings.TrimSuffix(portalURL, "/"), hc: reqid.Client(briefWordsTimeout),
		every: 15 * time.Minute, logger: logger.Named("daily-brief"), nowFn: time.Now, claim: sharedcache.ClaimOnce}
}

// Run ticks every 15 minutes until ctx ends.
func (j *DailyBrief) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sent, err := j.tick(ctx)
			if err != nil {
				j.logger.Warn("daily brief scan failed", zap.Error(err))
			} else if sent > 0 {
				j.logger.Info("daily briefs sent", zap.Int("tenants", sent))
			}
		}
	}
}

func (j *DailyBrief) tick(ctx context.Context) (int, error) {
	if j.notif == nil {
		return 0, nil
	}
	sent := 0
	err := forEachCRMTenant(ctx, j.db, func(t *ent.Tenant) {
		ok, err := j.forTenant(ctx, t.ID)
		if err != nil {
			j.logger.Warn("daily brief failed", zap.String("tenant", t.ID.String()), zap.Error(err))
		}
		if ok {
			sent++
		}
	})
	return sent, err
}

// forTenant sends today's brief for one tenant when it is due.
func (j *DailyBrief) forTenant(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	t, err := j.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return false, err
	}
	briefOn := true
	if v, ok := t.Metadata[DailyBriefOptOutKey].(bool); ok && !v {
		briefOn = false
	}
	// The list of leads nobody contacted yet (owner, 2026-11-24) rides on the brief, and goes out
	// on its own when the brief is off or has nothing to say.
	lr, _ := leadresponse.Load(ctx, j.db, t)
	if !briefOn && !lr.DailyList {
		return false, nil
	}
	tz := ""
	if t.Timezone != nil {
		tz = *t.Timezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		loc, _ = time.LoadLocation("Africa/Nairobi")
		if loc == nil {
			loc = time.FixedZone("EAT", 3*3600)
		}
	}
	now := j.nowFn().In(loc)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	if now.Sub(dayStart) < briefSendAfter {
		return false, nil
	}
	date := dayStart.Format("2006-01-02")
	// Claim before any work, so replicas and later ticks skip it; a failure after
	// the claim loses that day's brief rather than sending it twice.
	if !j.claim(ctx, "marketflow:os-brief:"+tenantID.String()+":"+date, 36*time.Hour) {
		return false, nil
	}
	var waiting uncontactedList
	if lr.DailyList {
		if waiting, err = uncontactedLeads(ctx, j.db, tenantID, now); err != nil {
			j.logger.Warn("uncontacted leads not read", zap.String("tenant", tenantID.String()), zap.Error(err))
		}
	}
	var metrics []marketingos.BriefMetric
	if briefOn {
		if metrics, err = j.svc.BriefMetrics(ctx, tenantID, dayStart); err != nil {
			return false, err
		}
	}
	hasBrief := briefOn && marketingos.HasActivity(metrics)
	if !hasBrief && waiting.Total == 0 {
		return false, nil
	}
	recipients, err := tenantAdminEmails(ctx, j.db, tenantID, briefRoles)
	if err != nil || len(recipients) == 0 {
		return false, err
	}
	leadsLink := j.portalURL + "/" + t.Slug + "/leads?status=new"
	var subject, body string
	var words briefWords
	if hasBrief {
		lang := "en"
		if strings.EqualFold(stringOr(t.Metadata["brief_language"], ""), "sw") {
			lang = "sw"
		}
		words = j.words(ctx, lang, metrics)
		subject = fmt.Sprintf("Your marketing brief for %s", dayStart.AddDate(0, 0, -1).Format("Mon 2 Jan"))
		body = renderBrief(t.Name, metrics, words, j.portalURL+"/"+t.Slug+"/dashboard")
		if waiting.Total > 0 {
			body = renderUncontacted(waiting, now, leadsLink) + "\n\n" + body
		}
	} else {
		subject = fmt.Sprintf("%d %s still waiting for a reply", waiting.Total, pickWord(waiting.Total, "lead", "leads"))
		body = "Good morning, " + t.Name + ".\n\n" + renderUncontacted(waiting, now, leadsLink) +
			"\n\nTo stop this list, switch off the daily list in MarketFlow under Settings, Lead response."
	}
	delivered := false
	for _, email := range recipients {
		err := j.notif.Send(ctx, tenantID.String(), notifications.Message{
			Channel:        "email",
			Recipient:      email,
			Subject:        subject,
			Body:           body,
			Metadata:       map[string]string{"source": "marketflow-worker", "kind": "daily_brief"},
			IdempotencyKey: "os-brief-" + tenantID.String() + "-" + date + "-" + email,
		})
		if err != nil {
			j.logger.Warn("daily brief not sent", zap.String("tenant", tenantID.String()), zap.Error(err))
			continue
		}
		delivered = true
	}
	// WhatsApp (Sprint 17): the template outside the window, only once Meta approved it.
	if hasBrief && j.sendWhatsApp(ctx, t, date, dayStart.AddDate(0, 0, -1), words) > 0 {
		delivered = true
	}
	return delivered, nil
}

// briefWords is marketflow-ai's reply.
type briefWords struct {
	Highlights []string `json:"highlights"`
	Insights   []string `json:"insights"`
	Actions    []string `json:"actions"`
}

// words asks marketflow-ai for the highlights and wording. On any failure the
// brief still goes out with the numbers alone.
func (j *DailyBrief) words(ctx context.Context, lang string, metrics []marketingos.BriefMetric) briefWords {
	var out briefWords
	if j.aiURL == "" || j.serviceKey == "" {
		return out
	}
	j.aiMu.Lock()
	skip := j.nowFn().Before(j.aiDownUntil)
	j.aiMu.Unlock()
	if skip {
		return out
	}
	m := make([]any, 0, len(metrics))
	for _, x := range metrics {
		m = append(m, x)
	}
	if err := agentS2SCall(ctx, j.hc, j.aiURL+"/api/v1/internal/os/daily-brief", j.serviceKey,
		map[string]any{"language": lang, "metrics": m}, &out); err != nil {
		j.logger.Warn("daily brief wording unavailable; numbers-only briefs for a while", zap.Error(err),
			zap.Duration("skip_for", briefWordsBackoff))
		j.aiMu.Lock()
		j.aiDownUntil = j.nowFn().Add(briefWordsBackoff)
		j.aiMu.Unlock()
		return briefWords{}
	}
	return out
}

// renderBrief builds the email. Every number comes from metrics; model text is
// escaped and limited to the insight and action lines.
// renderBrief writes the brief as plain-text paragraphs separated by blank
// lines. notifications-api's broadcast/message template renders each one as an
// email paragraph and escapes it, so the text stays raw here (no HTML: direct
// messages have no raw-HTML path).
func renderBrief(tenantName string, metrics []marketingos.BriefMetric, w briefWords, link string) string {
	parts := []string{"Good morning, " + tenantName + ". Here is yesterday against your 7-day average."}
	lines := make([]string, 0, len(metrics))
	for _, m := range metrics {
		lines = append(lines, fmt.Sprintf("%s: %s (%s)", m.Label, fmtMetric(m.Value, m.Unit), changeLabel(m.Value, m.Baseline)))
	}
	if len(lines) > 0 {
		parts = append(parts, strings.Join(lines, "\n"))
	}
	if len(w.Insights) > 0 {
		parts = append(parts, "What changed:\n- "+strings.Join(w.Insights, "\n- "))
	}
	if len(w.Actions) > 0 {
		numbered := make([]string, len(w.Actions))
		for i, s := range w.Actions {
			numbered[i] = fmt.Sprintf("%d. %s", i+1, s)
		}
		parts = append(parts, "Next actions:\n"+strings.Join(numbered, "\n"))
	}
	parts = append(parts, "Open your dashboard: "+link,
		"To stop these emails, switch off the morning brief in MarketFlow under Settings, Brand context.")
	return strings.Join(parts, "\n\n")
}

// maxListedUncontacted bounds the leads the daily list names; the rest are counted.
const maxListedUncontacted = 30

// uncontactedList is the tenant's leads still new, arrived since lead response went live.
type uncontactedList struct {
	Total int
	Leads []*ent.Lead
}

// uncontactedLeads reads the leads nobody contacted yet, oldest first, served by
// leads(tenant_id, status).
func uncontactedLeads(ctx context.Context, db *ent.Client, tenantID uuid.UUID, now time.Time) (uncontactedList, error) {
	started, ok := leadresponse.StartedAt(ctx, db)
	if !ok {
		return uncontactedList{}, nil
	}
	q := db.Lead.Query().Where(lead.TenantID(tenantID), lead.StatusEQ(leadresponse.StatusNew), lead.CreatedAtGTE(started), lead.CreatedAtLTE(now))
	total, err := q.Clone().Count(ctx)
	if err != nil || total == 0 {
		return uncontactedList{}, err
	}
	rows, err := q.Order(ent.Asc(lead.FieldCreatedAt)).Limit(maxListedUncontacted).All(ctx)
	if err != nil {
		return uncontactedList{}, err
	}
	return uncontactedList{Total: total, Leads: rows}, nil
}

// renderUncontacted is the daily list paragraph: each lead with how long it has waited.
func renderUncontacted(l uncontactedList, now time.Time, link string) string {
	lines := []string{fmt.Sprintf("%d %s still waiting for a reply:", l.Total, pickWord(l.Total, "lead is", "leads are"))}
	for _, ld := range l.Leads {
		line := "- " + leadDisplayName(ld) + ", waiting " + waitedFor(now.Sub(ld.CreatedAt))
		if it := strings.TrimSpace(deref(ld.Interest)); it != "" {
			line += " (" + it + ")"
		}
		lines = append(lines, line)
	}
	if more := l.Total - len(l.Leads); more > 0 {
		lines = append(lines, fmt.Sprintf("- and %d more", more))
	}
	lines = append(lines, "Answer them: "+link)
	return strings.Join(lines, "\n")
}

// waitedFor writes a waiting time as whole days, else hours, else minutes.
func waitedFor(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	case d >= time.Hour:
		return "1 hour"
	}
	return fmt.Sprintf("%d minutes", int(d/time.Minute))
}

func pickWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func fmtMetric(v float64, unit string) string {
	s := fmt.Sprintf("%.0f", v)
	if unit == "KES" {
		return "KES " + commas(s)
	}
	if unit == "min" {
		return s + " min"
	}
	if len(unit) == 3 && unit == strings.ToUpper(unit) { // an ad account billed in another currency
		whole, cents, _ := strings.Cut(fmt.Sprintf("%.2f", v), ".")
		return unit + " " + commas(whole) + "." + cents
	}
	return s
}

func changeLabel(v, base float64) string {
	if base == 0 {
		if v == 0 {
			return "no change"
		}
		return "new"
	}
	d := (v - base) / base * 100
	switch {
	case d >= 0.5:
		return fmt.Sprintf("up %.0f%%", d)
	case d <= -0.5:
		return fmt.Sprintf("down %.0f%%", -d)
	}
	return "flat"
}

func commas(s string) string {
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func stringOr(v any, def string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return def
}
