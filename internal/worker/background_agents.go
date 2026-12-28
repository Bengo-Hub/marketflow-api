package worker

// background_agents.go holds the agents that start on an event: the lead scorer, the follow-up of a
// qualified lead, and the runner of the businesses' own custom agents. The follow-up tasks for quiet
// leads and deals are a daily job (crm_followups.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/custom_agents"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

// truncateStr cuts s to at most n bytes and never inside a character: Postgres refuses the half
// character a plain cut leaves, and the whole row with it.
func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

// LeadScorerAgent rescores a lead when it arrives (lead.created) and when something is logged on it
// (crm.activity.logged). RecalculateScore announces a lead that reaches the qualified mark.
type LeadScorerAgent struct {
	db     *ent.Client
	logger *zap.Logger
}

func (a *LeadScorerAgent) Subject() string { return leads.LeadCreatedTopic }
func (a *LeadScorerAgent) Durable() string { return "marketflow-worker-agent-lead-scorer" }

func (a *LeadScorerAgent) Handle(ctx context.Context, msg jetstream.Msg) error {
	ev, err := decodeLeadCreated(msg.Data())
	if err != nil {
		return dropPoison(a.logger, msg, "decode lead.created", err)
	}
	return a.rescore(ctx, ev.TenantID.String(), ev.LeadID.String())
}

// rescore recomputes the lead's score. It writes no timeline entry, so a crm.activity.logged rescore
// cannot set itself off.
func (a *LeadScorerAgent) rescore(ctx context.Context, tenantID, leadID string) error {
	if a.db == nil {
		return nil
	}
	tid, err := uuid.Parse(tenantID)
	if err != nil {
		return nil
	}
	lid, err := uuid.Parse(leadID)
	if err != nil {
		return nil
	}
	if _, err := leads.NewService(a.db, a.logger).RecalculateScore(ctx, tid, lid); err != nil && !ent.IsNotFound(err) {
		return fmt.Errorf("lead scorer: %w", err)
	}
	return nil
}

// ActivityLoggedLeadScorerAgent handles crm.activity.logged for lead rescoring.
type ActivityLoggedLeadScorerAgent struct {
	*LeadScorerAgent
}

func (a *ActivityLoggedLeadScorerAgent) Subject() string { return "crm.activity.logged" }
func (a *ActivityLoggedLeadScorerAgent) Durable() string {
	return "marketflow-worker-agent-activity-lead-scorer"
}

func (a *ActivityLoggedLeadScorerAgent) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev struct {
		TenantID   string `json:"tenant_id"`
		EntityType string `json:"entity_type"`
		EntityID   string `json:"entity_id"`
	}
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return nil
	}
	if ev.EntityType != "lead" {
		return nil
	}
	return a.rescore(ctx, ev.TenantID, ev.EntityID)
}

// LeadQualifiedHandler enrols a lead that became qualified in the business's own active
// "lead.qualified" sequence, once. A business without one gets nothing.
type LeadQualifiedHandler struct {
	db     *ent.Client
	logger *zap.Logger
	kick   func()
}

func (h *LeadQualifiedHandler) Subject() string { return leads.LeadQualifiedTopic }

// Durable keeps the name of the consumer that production already has on this subject.
func (h *LeadQualifiedHandler) Durable() string { return "marketflow-worker-agent-nurture-enhancer" }

func (h *LeadQualifiedHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev leads.LeadQualifiedPayload
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return dropPoison(h.logger, msg, "decode crm.lead.qualified", err)
	}
	tenantID, terr := uuid.Parse(ev.TenantID)
	leadID, lerr := uuid.Parse(ev.LeadID)
	if err := errors.Join(terr, lerr); err != nil {
		return dropPoison(h.logger, msg, "crm.lead.qualified without tenant or lead id", err)
	}
	if h.db == nil {
		return nil
	}
	l, err := h.db.Lead.Query().Where(lead.ID(leadID), lead.TenantID(tenantID)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("qualified lead: %w", err)
	}
	return enrolQualified(ctx, h.db, h.logger, h.kick, l)
}

// CustomAgentExecutionConsumer subscribes to crm.agent.run_requested and executes
// custom agents by calling marketflow-ai /api/v1/agent/run (S2S).
type CustomAgentExecutionConsumer struct {
	db         *ent.Client
	aiBaseURL  string
	serviceKey string
	logger     *zap.Logger
	hc         *http.Client
	autopilot  *AutopilotRunner // runs ad_autopilot agents (autopilot_run.go)
	// rdb reads today's ideas for the content planner (content_planner.go); nil sends none.
	rdb *redis.Client
}

func (c *CustomAgentExecutionConsumer) Subject() string { return "crm.agent.run_requested" }
func (c *CustomAgentExecutionConsumer) Durable() string { return "crm-agent-run-requested" }

func (c *CustomAgentExecutionConsumer) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev struct {
		RunID    string         `json:"run_id"`
		AgentID  string         `json:"agent_id"`
		TenantID string         `json:"tenant_id"`
		Payload  map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return dropPoison(c.logger, msg, "custom agent consumer: unmarshal", err)
	}

	runID, err := uuid.Parse(ev.RunID)
	if err != nil {
		return dropPoison(c.logger, msg, "bad run_id", err)
	}
	agentID, err := uuid.Parse(ev.AgentID)
	if err != nil {
		return dropPoison(c.logger, msg, "bad agent_id", err)
	}
	tenantID, err := uuid.Parse(ev.TenantID)
	if err != nil {
		return dropPoison(c.logger, msg, "bad tenant_id", err)
	}

	run, err := c.db.AgentRun.Get(ctx, runID)
	if err != nil {
		if ent.IsNotFound(err) {
			return dropPoison(c.logger, msg, "agent run not found", err)
		}
		return fmt.Errorf("custom agent execution: get run: %w", err)
	}
	agent, err := c.db.CustomAgent.Get(ctx, agentID)
	if err != nil {
		if ent.IsNotFound(err) {
			c.finishRun(ctx, runID, "failed", "the agent no longer exists", nil)
			_ = msg.Ack()
			return nil
		}
		// Transient DB error: Nak via the wrapper so it retries.
		return fmt.Errorf("custom agent execution: get agent: %w", err)
	}
	if agent.TenantID != tenantID || run.TenantID != tenantID || run.CustomAgentID != agentID {
		return dropPoison(c.logger, msg, "custom agent run tenant mismatch", fmt.Errorf("run %s", runID))
	}
	// Manual runs work on inactive agents (testing before switching one on);
	// schedule and event triggers only run active agents.
	if !agent.IsActive && run.TriggeredBy != "manual" {
		c.finishRun(ctx, runID, "failed", "the agent is switched off", nil)
		_ = msg.Ack()
		return nil
	}

	// Claim the run: pending to running, once. A redelivered message finds it
	// claimed and stops, so an agent never runs twice for one trigger.
	claimed, err := c.db.AgentRun.Update().
		Where(agentrun.ID(runID), agentrun.StatusEQ("pending")).
		SetStatus("running").
		SetTrace(map[string]any{claimedAtKey: time.Now().UTC().Format(time.RFC3339)}). // agent_run_reaper.go
		Save(ctx)
	if err != nil {
		return fmt.Errorf("custom agent execution: claim run: %w", err)
	}
	if claimed == 0 {
		_ = msg.Ack()
		return nil
	}

	// An ad autopilot runs in deterministic code and ends at a draft for review; it never goes
	// through the LLM tool loop below.
	if kind, _ := agent.Metadata["kind"].(string); kind == custom_agents.KindAdAutopilot && c.autopilot != nil {
		c.runAutopilot(ctx, agent, run)
		_ = msg.Ack()
		return nil
	}
	// A content planner asks the strategist for next week's calendar and saves it as a proposal;
	// nothing is made before a person approves it (content_planner.go).
	if custom_agents.IsContentPlanner(agent) {
		if err := c.runPlanner(ctx, agent, run); err != nil {
			return err // released for a retry with the consumer's backoff
		}
		_ = msg.Ack()
		return nil
	}

	payload := map[string]any{
		"run_id":         runID.String(),
		"system_prompt":  agent.SystemPrompt,
		"allowed_tools":  agent.AllowedTools,
		"max_iterations": agent.MaxIterations,
		"tenant_id":      ev.TenantID,
		"context":        ev.Payload,
		// Automatic (event and schedule) runs cost the tenant one AI credit,
		// charged by marketflow-ai; Run now stays free.
		"billable": run.TriggeredBy != "manual",
	}
	callCtx, cancel := context.WithTimeout(ctx, agentCallTimeout)
	defer cancel()

	var out agentRunResponse
	if err := agentS2SCall(callCtx, c.hc, c.aiBaseURL+"/api/v1/agent/run", c.serviceKey, payload, &out); err != nil {
		if retryableS2S(err) && ctx.Err() == nil {
			// marketflow-ai is down, busy or slow: give the run back and let the consumer redeliver
			// it later (consume.go). The run is charged once per run id on the AI side, so a retry
			// never charges twice. OnFinalFailure records the give-up.
			c.logger.Warn("custom agent AI call failed; retrying later", zap.String("run_id", runID.String()), zap.Error(err))
			c.releaseRun(ctx, runID, err)
			return fmt.Errorf("custom agent AI call: %w", err)
		}
		c.logger.Warn("custom agent AI call failed", zap.String("run_id", runID.String()), zap.Error(err))
		c.finishRun(ctx, runID, "failed", err.Error(), nil)
		_ = msg.Ack()
		return nil
	}
	status := "completed"
	errMsg := ""
	if out.Status != "completed" {
		status, errMsg = "failed", out.Error
	}
	c.finishRun(ctx, runID, status, errMsg, &out)
	if status == "completed" {
		_, _ = c.db.CustomAgent.UpdateOneID(agentID).AddRunCount(1).SetLastRunAt(time.Now()).Save(ctx)
	}
	c.logger.Info("custom agent run finished", zap.String("run_id", runID.String()), zap.String("status", status),
		zap.Int("tokens", out.TotalTokens), zap.Int("tool_calls", out.ToolCalls))
	_ = msg.Ack()
	return nil
}

// agentRunResponse is marketflow-ai's /api/v1/agent/run reply.
type agentRunResponse struct {
	Status       string `json:"status"`
	Error        string `json:"error"`
	Answer       string `json:"answer"`
	Trace        any    `json:"trace"`
	TotalTokens  int    `json:"total_tokens"`
	ToolCalls    int    `json:"tool_calls"`
	Iterations   int    `json:"iterations"`
	StoppedEarly bool   `json:"stopped_early"`
	StopReason   string `json:"stop_reason"`
}

// outcomeContext outlives ctx for the write that settles a run: a run whose time ran out, or that a
// shutdown cut off, must still be recorded, or it shows as running for good.
func outcomeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
}

// releaseRun gives a claimed run back to pending, so the redelivered message can claim it again.
func (c *CustomAgentExecutionConsumer) releaseRun(ctx context.Context, runID uuid.UUID, cause error) {
	ctx, cancel := outcomeContext(ctx)
	defer cancel()
	if _, err := c.db.AgentRun.Update().Where(agentrun.ID(runID), agentrun.StatusEQ("running")).
		SetStatus("pending").SetErrorMessage(truncateStr("retrying: "+cause.Error(), 1000)).Save(ctx); err != nil {
		c.logger.Error("custom agent run: release for retry", zap.String("run_id", runID.String()), zap.Error(err))
	}
}

// finishRun records the outcome; the answer and the loop trace go into the
// run's trace JSON so the run history shows what the agent did.
func (c *CustomAgentExecutionConsumer) finishRun(ctx context.Context, runID uuid.UUID, status, errMsg string, out *agentRunResponse) {
	ctx, cancel := outcomeContext(ctx)
	defer cancel()
	upd := c.db.AgentRun.UpdateOneID(runID).SetStatus(status).SetFinishedAt(time.Now())
	if errMsg != "" {
		upd.SetErrorMessage(truncateStr(errMsg, 1000))
	}
	if out != nil {
		upd.SetTotalTokens(out.TotalTokens).SetToolCallsN(out.ToolCalls).SetTrace(map[string]any{
			"answer":        truncateStr(out.Answer, 8000),
			"iterations":    out.Iterations,
			"steps":         out.Trace,
			"stopped_early": out.StoppedEarly,
			"stop_reason":   out.StopReason,
		})
	}
	if _, err := upd.Save(ctx); err != nil {
		c.logger.Error("custom agent run: record outcome", zap.String("run_id", runID.String()), zap.Error(err))
	}
}

// agentCallTimeout bounds one call to marketflow-ai's agent loop. The HTTP client's own timeout is
// a little longer (NewRegistry), so this one decides.
const agentCallTimeout = 100 * time.Second

// s2sStatusError is a non-2xx reply from marketflow-ai.
type s2sStatusError struct {
	URL  string
	Code int
	Body string
}

func (e *s2sStatusError) Error() string {
	return fmt.Sprintf("s2s %s: status %d: %s", e.URL, e.Code, e.Body)
}

// retryableS2S reports whether a failed call may work later: no answer at all (network, timeout)
// or a 429 or 5xx. Our own bad request (another 4xx) and an unreadable reply are not retried.
func retryableS2S(err error) bool {
	var se *s2sStatusError
	if errors.As(err, &se) {
		return se.Code == http.StatusTooManyRequests || se.Code >= 500
	}
	return !strings.Contains(err.Error(), ": decode: ")
}

// OnFinalFailure records a run whose last delivery still could not reach marketflow-ai.
func (c *CustomAgentExecutionConsumer) OnFinalFailure(ctx context.Context, msg jetstream.Msg) {
	var ev struct {
		RunID string `json:"run_id"`
	}
	if json.Unmarshal(eventBody(msg.Data()), &ev) != nil {
		return
	}
	runID, err := uuid.Parse(ev.RunID)
	if err != nil {
		return
	}
	ctx, cancel := outcomeContext(ctx)
	defer cancel()
	if _, err := c.db.AgentRun.Update().Where(agentrun.ID(runID), agentrun.StatusIn("pending", "running")).
		SetStatus("failed").SetFinishedAt(time.Now()).
		SetErrorMessage("the AI service did not answer after 5 tries; run the agent again").Save(ctx); err != nil {
		c.logger.Error("custom agent run: record final failure", zap.String("run_id", runID.String()), zap.Error(err))
	}
}

// agentS2SCall posts body and decodes the JSON reply into out.
func agentS2SCall(ctx context.Context, hc *http.Client, url, serviceKey string, body map[string]any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", serviceKey)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 300 {
		return &s2sStatusError{URL: url, Code: resp.StatusCode, Body: truncateStr(string(rb), 200)}
	}
	if err := json.Unmarshal(rb, out); err != nil {
		return fmt.Errorf("s2s %s: decode: %w", url, err)
	}
	return nil
}

// crmTenantPage bounds one keyset page of the tenant walk.
const crmTenantPage = 200

// forEachCRMTenant calls fn for every tenant with at least one lead, in id order, a page of tenants
// at a time. Each tenant costs one indexed LIMIT 1 lookup, so the cost follows the number of tenants,
// never the number of leads.
func forEachCRMTenant(ctx context.Context, db *ent.Client, fn func(*ent.Tenant)) error {
	var after uuid.UUID
	for {
		q := db.Tenant.Query().Order(ent.Asc(tenant.FieldID)).Limit(crmTenantPage)
		if after != uuid.Nil {
			q = q.Where(tenant.IDGT(after))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return err
		}
		for _, t := range rows {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			has, err := db.Lead.Query().Where(lead.TenantID(t.ID)).Exist(ctx)
			if err != nil {
				return err
			}
			if has {
				fn(t)
			}
		}
		if len(rows) < crmTenantPage {
			return nil
		}
		after = rows[len(rows)-1].ID
	}
}
