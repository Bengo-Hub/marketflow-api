package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
	"github.com/bengobox/marketflow-api/internal/modules/custom_agents"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
	"github.com/bengobox/marketflow-api/internal/modules/todayprompts"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// Content planner runs (Sprint 20 #84). The planner asks marketflow-ai's strategist for next
// week's calendar (POST /api/v1/internal/os/content-calendar), with the ad autopilot's offerings
// and the learning loop's results, and saves the calendar as a proposal. Approval hands its ad
// candidates to the ad autopilot (custom_agents.handOffCalendar). Nothing is made before that.

// plannerCalendarResponse is marketflow-ai's reply.
type plannerCalendarResponse struct {
	Status   string         `json:"status"`
	Error    string         `json:"error"`
	Calendar map[string]any `json:"calendar"`
	Findings []any          `json:"findings"`
}

// nextMonday is the Monday after now in loc (a run on a Monday plans the following week).
func nextMonday(now time.Time, loc *time.Location) time.Time {
	d := now.In(loc)
	days := (8 - int(d.Weekday())) % 7
	if days == 0 {
		days = 7
	}
	y, m, day := d.AddDate(0, 0, days).Date()
	return time.Date(y, m, day, 0, 0, 0, 0, loc)
}

// plannerOfferingNames are the hand-off autopilot's offering names (what its drafts can be about).
func plannerOfferingNames(handoff *ent.CustomAgent) []string {
	if handoff == nil {
		return nil
	}
	_, offerings, err := custom_agents.ReadAutopilot(handoff)
	if err != nil {
		return nil
	}
	var out []string
	for _, o := range offerings {
		if n, _ := o["name"].(string); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// runPlanner makes one planner run. A marketflow-ai that is down or busy releases the run and
// returns the error, so the consumer redelivers it with its backoff (10 s, 1 min, 5 min, 10 min)
// and records the give-up after the last try (OnFinalFailure); anything else ends the run here.
func (c *CustomAgentExecutionConsumer) runPlanner(ctx context.Context, planner *ent.CustomAgent, run *ent.AgentRun) error {
	cfg, _ := custom_agents.ReadPlanner(planner)
	svc := custom_agents.NewService(c.db, c.logger)
	handoff := svc.PlannerHandoff(ctx, planner.TenantID, cfg)
	var results []string
	if t, err := c.db.Tenant.Get(ctx, planner.TenantID); err == nil {
		results = learning.ResultLines(t.Metadata)
	}
	week := nextMonday(time.Now(), tenantLocation(ctx, c.db, planner.TenantID)).Format("2006-01-02")
	notes := ""
	if planner.SystemPrompt != nil {
		notes = *planner.SystemPrompt
	}
	payload := map[string]any{
		"run_id": run.ID.String(), "tenant_id": planner.TenantID.String(), "week_start": week,
		"offerings": plannerOfferingNames(handoff), "platforms": cfg.Platforms, "notes": notes,
		"learnings": results, "billable": run.TriggeredBy != "manual",
		"ideas": plannerIdeas(ctx, c.rdb, c.db, planner.TenantID),
	}
	callCtx, cancel := context.WithTimeout(ctx, agentCallTimeout)
	defer cancel()
	var out plannerCalendarResponse
	if err := agentS2SCall(callCtx, c.hc, c.aiBaseURL+"/api/v1/internal/os/content-calendar", c.serviceKey, payload, &out); err != nil {
		if retryableS2S(err) && ctx.Err() == nil {
			c.logger.Warn("content planner AI call failed; retrying later", zap.String("run_id", run.ID.String()), zap.Error(err))
			if _, rerr := c.db.AgentRun.Update().Where(agentrun.ID(run.ID), agentrun.StatusEQ("running")).
				SetStatus("pending").SetErrorMessage(truncateStr("retrying: "+err.Error(), 1000)).Save(ctx); rerr != nil {
				c.logger.Error("content planner: release for retry", zap.String("run_id", run.ID.String()), zap.Error(rerr))
			}
			return fmt.Errorf("content planner AI call: %w", err)
		}
		c.finishPlanner(ctx, run.ID, "failed", err.Error(), nil)
		return nil
	}
	if out.Status != "completed" || len(out.Calendar) == 0 {
		msg := out.Error
		if msg == "" {
			msg = "the strategist did not return a calendar"
		}
		c.finishPlanner(ctx, run.ID, "failed", msg, nil)
		return nil
	}
	p, err := svc.SaveCalendarProposal(ctx, planner, run.ID, week, out.Calendar, handoff)
	if err != nil {
		c.finishPlanner(ctx, run.ID, "failed", "the calendar could not be saved for approval: "+err.Error(), nil)
		return nil
	}
	c.finishPlanner(ctx, run.ID, "completed", "", map[string]any{
		"calendar": out.Calendar, "findings": out.Findings, "proposal_id": p.ID.String(), "week_start": week,
	})
	_, _ = c.db.CustomAgent.UpdateOneID(planner.ID).AddRunCount(1).SetLastRunAt(time.Now()).Save(ctx)
	if c.autopilot != nil {
		c.autopilot.tellPaidSkip(ctx, planner, "Next week's content calendar is ready for your approval",
			fmt.Sprintf("Your agent \"%s\" planned the posts for the week of %s. Nothing is made until you approve the calendar; "+
				"then its ad ideas go to your ad autopilot as drafts, and each draft waits for your approval too.\n\nReview it here: %s",
				planner.Name, week, c.autopilot.portalLink(ctx, planner, "/settings/agents")),
			"planner_calendar", "planner-calendar-"+run.ID.String())
	}
	return nil
}

// finishPlanner records a planner run's outcome.
func (c *CustomAgentExecutionConsumer) finishPlanner(ctx context.Context, runID uuid.UUID, status, errMsg string, trace map[string]any) {
	upd := c.db.AgentRun.UpdateOneID(runID).SetStatus(status).SetFinishedAt(time.Now())
	if errMsg != "" {
		upd.SetErrorMessage(truncateStr(errMsg, 1000))
	}
	if trace != nil {
		if b, err := json.Marshal(trace); err == nil && len(b) < 256<<10 {
			upd.SetTrace(trace)
		}
	}
	if _, err := upd.Save(ctx); err != nil {
		c.logger.Error("content planner: record outcome", zap.String("run_id", runID.String()), zap.Error(err))
	}
}

// plannerIdeas are today's "Made for you today" ideas for the business as "title: angle" lines, read
// from their cache (todayprompts). None when the cache is cold or Redis is not set: the planner
// never waits on writing them.
func plannerIdeas(ctx context.Context, rdb *redis.Client, db *ent.Client, tenantID uuid.UUID) []string {
	if rdb == nil {
		return nil
	}
	date := time.Now().In(tenantLocation(ctx, db, tenantID)).Format("2006-01-02")
	items, ok := todayprompts.Cached(ctx, rdb, tenantID, date)
	if !ok {
		return nil
	}
	return ideaLines(items)
}

// ideaLines are the ideas as "title: angle" lines, empty ones left out.
func ideaLines(items []todayprompts.Prompt) []string {
	out := make([]string, 0, len(items))
	for _, p := range items {
		line := strings.TrimSpace(p.Title)
		if a := strings.TrimSpace(p.Angle); a != "" {
			line += ": " + a
		}
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}
