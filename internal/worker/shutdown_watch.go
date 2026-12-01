package worker

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Model shutdown watcher (Sprint 15): providers retire models on announced dates (published on
// their deprecation pages, not through an API). The platform owner records them in the platform
// service_config `models.shutdown_dates` ({"model id": "YYYY-MM-DD"}); once a day this job warns
// the platform owner (Slack and email) 30 days and 7 days before each date, once per model and
// step, so a route can be moved before its model stops answering.
const ShutdownDatesKey = "models.shutdown_dates"

// shutdownSteps are the warnings before a shutdown, in days.
var shutdownSteps = []int{30, 7}

// ShutdownWatch is the daily job.
type ShutdownWatch struct {
	db     *ent.Client
	claim  func(ctx context.Context, key string, ttl time.Duration) bool
	alert  *PlatformAlert
	logger *zap.Logger
	nowFn  func() time.Time
}

// NewShutdownWatch builds the job.
func NewShutdownWatch(db *ent.Client, claim func(ctx context.Context, key string, ttl time.Duration) bool, alert *PlatformAlert, logger *zap.Logger) *ShutdownWatch {
	return &ShutdownWatch{db: db, claim: claim, alert: alert, logger: logger.Named("shutdown-watch"), nowFn: time.Now}
}

// Run checks once a day (one pod through claim) until ctx ends.
func (w *ShutdownWatch) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		day := w.nowFn().UTC().Format("2006-01-02")
		if w.claim == nil || w.claim(ctx, "mf:shutdown-watch:"+day, 26*time.Hour) {
			w.check(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// shutdownNotice is one model whose shutdown is at or inside a warning step.
type shutdownNotice struct {
	Model string
	Date  time.Time
	Days  int
	Step  int
}

// dueShutdowns are the models whose date is within a warning step today, the closest first.
// A date in the past or unreadable is skipped (the owner removes old rows).
func dueShutdowns(dates map[string]any, now time.Time) []shutdownNotice {
	today := now.UTC().Truncate(24 * time.Hour)
	var out []shutdownNotice
	for model, v := range dates {
		s, _ := v.(string)
		d, err := time.Parse("2006-01-02", strings.TrimSpace(s))
		if err != nil || strings.TrimSpace(model) == "" {
			continue
		}
		days := int(d.Sub(today).Hours() / 24)
		if days < 0 {
			continue
		}
		step := 0
		for _, st := range shutdownSteps {
			if days <= st {
				step = st // the smallest step the date is inside
			}
		}
		if step > 0 {
			out = append(out, shutdownNotice{Model: model, Date: d, Days: days, Step: step})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Days < out[j].Days })
	return out
}

func (w *ShutdownWatch) check(ctx context.Context) {
	dates := svcconfig.Object(ctx, w.db, uuid.Nil, ShutdownDatesKey)
	for _, n := range dueShutdowns(dates, w.nowFn()) {
		// One warning per model, date and step, across pods and restarts.
		key := fmt.Sprintf("mf:shutdown-warned:%s:%s:%d", n.Model, n.Date.Format("2006-01-02"), n.Step)
		if w.claim != nil && !w.claim(ctx, key, 60*24*time.Hour) {
			continue
		}
		subject := fmt.Sprintf("Model %s shuts down in %d days", n.Model, n.Days)
		text := fmt.Sprintf("The provider retires %s on %s (%d days from today). Move any route or class that uses it "+
			"(Platform, AI providers and media routes) to another model before then, or it will start failing.",
			n.Model, n.Date.Format("2 January 2006"), n.Days)
		w.alert.Send(ctx, subject, text, "model_shutdown", key)
		w.logger.Info("model shutdown warned", zap.String("model", n.Model), zap.Int("days", n.Days))
	}
}
