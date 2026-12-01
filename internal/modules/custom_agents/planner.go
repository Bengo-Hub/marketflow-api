package custom_agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/customagent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Content planner agents (Sprint 20 #84, plan section 4.12): once a week the agent asks the team's
// strategist for next week's content calendar from the catalogue and saves it as a proposal. When
// a person approves the calendar, its ad candidates are handed to an ad autopilot agent, which
// drafts them through its own credit, ceiling and plan checks. Nothing is made before approval.

// KeyPlannerMaxDrafts caps how many drafts one approved calendar asks of the ad autopilot
// (service_config; default 3, 1 to 7).
const KeyPlannerMaxDrafts = "agents.planner.max_drafts"

// PlannerConfig is a content planner's metadata.planner.
type PlannerConfig struct {
	// HandoffAgentID is the ad autopilot that drafts the approved calendar's ad candidates; empty
	// picks the business's only switched-on ad autopilot.
	HandoffAgentID string   `json:"handoff_agent_id,omitempty"`
	Platforms      []string `json:"platforms,omitempty"`
	Weekday        int      `json:"weekday"`
	Time           string   `json:"time"`
}

var (
	plannerTime      = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	plannerPlatforms = map[string]bool{"facebook": true, "instagram": true, "tiktok": true, "youtube": true, "whatsapp": true, "linkedin": true}
)

// Validate checks the planner settings.
func (c *PlannerConfig) Validate() error {
	if c.Weekday < 0 || c.Weekday > 6 {
		return fmt.Errorf("%w: weekday must be 0 (Sunday) to 6 (Saturday)", ErrInvalid)
	}
	if c.Time == "" {
		c.Time = "08:00"
	}
	if !plannerTime.MatchString(c.Time) {
		return fmt.Errorf("%w: time must be HH:MM", ErrInvalid)
	}
	if c.HandoffAgentID != "" {
		if _, err := uuid.Parse(c.HandoffAgentID); err != nil {
			return fmt.Errorf("%w: handoff_agent_id must be an agent id", ErrInvalid)
		}
	}
	var ps []string
	for _, p := range c.Platforms {
		p = strings.ToLower(strings.TrimSpace(p))
		if !plannerPlatforms[p] {
			return fmt.Errorf("%w: unknown platform %q", ErrInvalid, p)
		}
		ps = append(ps, p)
	}
	c.Platforms = ps
	return nil
}

// ReadPlanner reads a content planner's settings; ok is false for any other agent.
func ReadPlanner(a *ent.CustomAgent) (PlannerConfig, bool) {
	var cfg PlannerConfig
	if kind, _ := a.Metadata["kind"].(string); kind != KindContentPlanner {
		return cfg, false
	}
	raw, err := json.Marshal(a.Metadata["planner"])
	if err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	return cfg, true
}

// IsContentPlanner reports whether an agent is a content planner.
func IsContentPlanner(a *ent.CustomAgent) bool {
	_, ok := ReadPlanner(a)
	return ok
}

// SavePlanner makes the agent a content planner on a weekly schedule. A planner is an Autopilot
// feature, so the plan must include marketflow_autopilot; the hand-off agent must be one of the
// business's ad autopilots.
func (s *Service) SavePlanner(ctx context.Context, tenantID, agentID uuid.UUID, cfg PlannerConfig) (*ent.CustomAgent, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	a, err := s.Get(ctx, tenantID, agentID)
	if err != nil {
		return nil, err
	}
	if isAutopilotAgent(a) {
		return nil, fmt.Errorf("%w: an ad autopilot cannot also be the content planner", ErrInvalid)
	}
	if err := s.checkAutopilot(ctx, tenantID, uuid.Nil, false); err != nil {
		return nil, err
	}
	if cfg.HandoffAgentID != "" {
		h, err := s.Get(ctx, tenantID, uuid.MustParse(cfg.HandoffAgentID))
		if err != nil || !isAutopilotAgent(h) {
			return nil, fmt.Errorf("%w: the hand-off agent must be one of your ad autopilots", ErrInvalid)
		}
	}
	raw, err := json.Marshal(map[string]any{"kind": KindContentPlanner, "planner": cfg})
	if err != nil {
		return nil, err
	}
	trigger := map[string]any{"frequency": "weekly", "time": cfg.Time, "weekday": float64(cfg.Weekday)}
	if err := ValidateTrigger(TriggerSchedule, trigger); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	n, err := s.client.CustomAgent.Update().
		Where(customagent.IDEQ(agentID), customagent.TenantID(tenantID)).
		SetTriggerType(TriggerSchedule).SetTriggerConfig(trigger).
		Modify(func(u *sql.UpdateBuilder) {
			u.Set(customagent.FieldMetadata, sql.ExprFunc(func(b *sql.Builder) {
				b.WriteString("(COALESCE(" + customagent.FieldMetadata + ", '{}'::jsonb) || ")
				b.Arg(string(raw))
				b.WriteString("::jsonb)")
			}))
		}).Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("save planner: %w", err)
	}
	if n == 0 {
		return nil, errAgentGone
	}
	return s.Get(ctx, tenantID, agentID)
}

// PlannerHandoff is the ad autopilot an approved calendar goes to: the configured one, else the
// business's only switched-on ad autopilot. nil when there is none (or more than one to choose
// from), so the calendar is kept without drafts.
func (s *Service) PlannerHandoff(ctx context.Context, tenantID uuid.UUID, cfg PlannerConfig) *ent.CustomAgent {
	if id, err := uuid.Parse(cfg.HandoffAgentID); err == nil {
		if a, err := s.Get(ctx, tenantID, id); err == nil && isAutopilotAgent(a) {
			return a
		}
		return nil
	}
	list, err := s.client.CustomAgent.Query().
		Where(customagent.TenantID(tenantID), customagent.IsActive(true), isAdAutopilot(), notTemplate()).Limit(2).All(ctx)
	if err != nil || len(list) != 1 {
		return nil
	}
	return list[0]
}

// SaveCalendarProposal saves a planner run's calendar as a proposal (the worker calls it).
func (s *Service) SaveCalendarProposal(ctx context.Context, planner *ent.CustomAgent, runID uuid.UUID, weekStart string, calendar map[string]any, handoff *ent.CustomAgent) (Proposal, error) {
	args := map[string]any{"week_start": weekStart, "calendar": calendar}
	if handoff != nil {
		args["handoff_agent_id"] = handoff.ID.String()
		args["handoff_agent_name"] = handoff.Name
	}
	items, _ := calendar["items"].([]any)
	summary := fmt.Sprintf("Content calendar for the week of %s: %d posts, %d ad candidates", weekStart, len(items), len(calendarAdItems(calendar)))
	return s.saveProposal(ctx, planner.TenantID, planner, runID, ToolContentCalendar, summary, args)
}

// calendarAdItems are a calendar's items marked as ad candidates.
func calendarAdItems(calendar map[string]any) []map[string]any {
	items, _ := calendar["items"].([]any)
	var out []map[string]any
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if ad, _ := m["ad_candidate"].(bool); ad {
			out = append(out, m)
		}
	}
	return out
}

// handOffCalendar runs an approved calendar: each ad candidate (up to the cap) becomes one run of
// the hand-off ad autopilot, which drafts it through its own checks and waits for approval like
// every autopilot draft. A run refused by the agent's daily cap or switch stops the hand-off, and
// the result says how many went.
func (s *Service) handOffCalendar(ctx context.Context, tenantID uuid.UUID, p Proposal) (string, map[string]any) {
	cal, _ := p.Args["calendar"].(map[string]any)
	ads := calendarAdItems(cal)
	id, _ := p.Args["handoff_agent_id"].(string)
	agentID, err := uuid.Parse(id)
	if err != nil || len(ads) == 0 {
		msg := "The calendar is approved. It has no ad candidates, so no drafts were asked for."
		if err != nil && len(ads) > 0 {
			msg = "The calendar is approved. No ad autopilot is set to make its ads, so no drafts were asked for; choose one in the planner's settings."
		}
		return ProposalDone, map[string]any{"message": msg, "runs": []string{}}
	}
	max := svcconfigInt(ctx, s.client, tenantID, KeyPlannerMaxDrafts, 3, 1, 7)
	if len(ads) > max {
		ads = ads[:max]
	}
	var runs []string
	stopped := ""
handoff:
	for _, it := range ads {
		field := func(k string) string { v, _ := it[k].(string); return trimRunes(v, 200) }
		run, err := s.TriggerAuto(ctx, tenantID, agentID, "planner", map[string]any{
			"proposal_id": p.ID.String(), "offering_name": field("offering"), "hook": field("hook"),
			"day": field("day"), "platform": field("platform"),
		})
		if err != nil {
			switch {
			case errors.Is(err, ErrNotActive):
				stopped = "the ad autopilot is switched off"
			case errors.Is(err, ErrDailyCap):
				stopped = "the ad autopilot reached its runs for today"
			default:
				s.logger.Warn("calendar hand-off failed", zap.String("proposal", p.ID.String()), zap.Error(err))
				stopped = "the ad autopilot could not be started"
			}
			break handoff
		}
		runs = append(runs, run.ID.String())
	}
	msg := fmt.Sprintf("The calendar is approved and %d ad draft(s) were asked of the ad autopilot. Each waits for your approval before anything is posted or paid for.", len(runs))
	if stopped != "" {
		msg += " It stopped early because " + stopped + "."
	}
	status := ProposalDone
	if len(runs) == 0 && stopped != "" {
		status = ProposalFailed
	}
	return status, map[string]any{"message": msg, "runs": runs, "open_path": "/studio/autopilot"}
}

// OfferingByName finds an autopilot offering by its name (the calendar's offering), ignoring case.
func OfferingByName(offerings []map[string]any, name string) map[string]any {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	for _, o := range offerings {
		if n, _ := o["name"].(string); strings.EqualFold(strings.TrimSpace(n), name) {
			return o
		}
	}
	return nil
}

// PutPlanner handles PUT /api/v1/agents/custom/{id}/planner (admins): make the agent the weekly
// content planner.
func (h *Handler) PutPlanner(w http.ResponseWriter, r *http.Request) {
	tenantID, id, ok := h.autopilotParams(w, r)
	if !ok {
		return
	}
	if h.CanAdmin != nil && !h.CanAdmin(r.Context(), tenantID) {
		httpapi.Error(w, http.StatusForbidden, "role_required", "only a MarketFlow admin can change this", nil)
		return
	}
	var cfg PlannerConfig
	if err := httpapi.DecodeJSON(r, &cfg); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	a, err := h.service.SavePlanner(r.Context(), tenantID, id, cfg)
	h.autopilotReply(w, a, err)
}
