package custom_agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Agent proposals (Sprint 20 #83 and #84, plan section 4.11): a custom agent's proposal tools and
// the content planner never act. Each saves a proposal, and only a person with an approving role
// turns it into work by pressing Approve. A proposal is an audit log row (event agents.proposal),
// the same pending-record pattern as the budget cards (adcampaigns), so no new table: the payload
// holds the tool, its arguments, the status and the outcome. Moving a proposal out of pending is
// one conditional update, so two presses never both act.

// EventProposal is the audit event of an agent proposal.
const EventProposal = "agents.proposal"

// Proposal tools a custom agent may list in allowed_tools (marketflow-ai agent/tools/proposals.go).
var ProposalTools = []string{"generate_ad_brief", "generate_script", "render_creative", "schedule_publish",
	"launch_campaign", "pause_campaign"}

// ToolContentCalendar is the content planner's weekly calendar; only the worker creates it.
const ToolContentCalendar = "content_calendar"

// Proposal statuses.
const (
	ProposalPending   = "pending"
	ProposalApproving = "approving"
	ProposalDone      = "done"
	// ProposalOpened is an approved proposal the person finishes on an existing screen (render,
	// post, launch), where that screen's own checks run before anything is spent.
	ProposalOpened    = "opened"
	ProposalDismissed = "dismissed"
	ProposalExpired   = "expired"
	ProposalFailed    = "failed"
)

// Settings (service_config, platform row or the tenant's own).
const (
	KeyProposalTTL        = "agents.proposals.ttl"         // default 72h, 1h to 30 days
	KeyProposalMaxPending = "agents.proposals.max_pending" // default 50 waiting per business, 1 to 500
	KeyProposalMaxPerRun  = "agents.proposals.max_per_run" // default 5 per run, 1 to 20
)

// Proposal errors the handlers answer with 4xx.
var (
	ErrProposalInvalid  = errors.New("invalid proposal")
	ErrProposalNotFound = errors.New("proposal not found")
	ErrProposalDecided  = errors.New("this proposal was already decided")
	ErrProposalExpired  = errors.New("this proposal expired; the agent proposes again on its next run")
	ErrProposalLimit    = errors.New("too many proposals are waiting; approve or dismiss some first")
)

// ErrHandOff tells Decide that an action cannot be done from the card (a campaign that runs on an
// ad platform is paused from its boost), so the person finishes it on the screen it names.
var ErrHandOff = errors.New("finish this on its own screen")

// Proposal is one proposal as the portal shows it.
type Proposal struct {
	ID        uuid.UUID      `json:"id"`
	AgentID   string         `json:"agent_id"`
	AgentName string         `json:"agent_name"`
	RunID     string         `json:"run_id"`
	Tool      string         `json:"tool"`
	Summary   string         `json:"summary"`
	Reason    string         `json:"reason,omitempty"`
	Args      map[string]any `json:"args"`
	Status    string         `json:"status"`
	CreatedAt time.Time      `json:"created_at"`
	ExpiresAt time.Time      `json:"expires_at"`
	DecidedBy string         `json:"decided_by,omitempty"`
	DecidedAt *time.Time     `json:"decided_at,omitempty"`
	// Result is what approval made: brief_id, version_id, open_path (the screen to finish on),
	// message, runs (planner hand-off).
	Result map[string]any `json:"result,omitempty"`
}

func (p Proposal) payload() map[string]any {
	m := map[string]any{
		"agent_id": p.AgentID, "agent_name": p.AgentName, "run_id": p.RunID, "tool": p.Tool, "summary": p.Summary,
		"reason": p.Reason, "args": p.Args, "status": p.Status,
		"created_at": p.CreatedAt.UTC().Format(time.RFC3339), "expires_at": p.ExpiresAt.UTC().Format(time.RFC3339),
	}
	if p.DecidedBy != "" {
		m["decided_by"] = p.DecidedBy
	}
	if p.DecidedAt != nil {
		m["decided_at"] = p.DecidedAt.UTC().Format(time.RFC3339)
	}
	if p.Result != nil {
		m["result"] = p.Result
	}
	return m
}

func proposalOf(row *ent.AuditLog) Proposal {
	pl := row.Payload
	s := func(k string) string { v, _ := pl[k].(string); return v }
	t := func(k string) time.Time { v, _ := time.Parse(time.RFC3339, s(k)); return v }
	p := Proposal{ID: row.ID, AgentID: s("agent_id"), AgentName: s("agent_name"), RunID: s("run_id"), Tool: s("tool"),
		Summary: s("summary"), Reason: s("reason"), Status: s("status"), DecidedBy: s("decided_by"),
		CreatedAt: t("created_at"), ExpiresAt: t("expires_at")}
	p.Args, _ = pl["args"].(map[string]any)
	p.Result, _ = pl["result"].(map[string]any)
	if d := t("decided_at"); !d.IsZero() {
		p.DecidedAt = &d
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = row.OccurredAt
	}
	return p
}

// expiredAt reports a pending proposal past its expiry (shown as expired before any write).
func (p Proposal) expiredAt(now time.Time) bool {
	return p.Status == ProposalPending && !p.ExpiresAt.IsZero() && now.After(p.ExpiresAt)
}

// ProposalActions are what approval runs, wired from the app (the Studio and the campaigns
// services), so this package does not depend on them. A nil action hands off to the screen.
type ProposalActions struct {
	// Brief creates a Studio brief and returns its id.
	Brief func(ctx context.Context, tenantID uuid.UUID, by *uuid.UUID, args map[string]any) (uuid.UUID, error)
	// Script queues a video ad script for a brief (its own credit and plan checks) and returns
	// the version id.
	Script func(ctx context.Context, tenantID, briefID uuid.UUID, videoKind string) (uuid.UUID, error)
	// Pause pauses a campaign; ErrHandOff when it runs on an ad platform.
	Pause func(ctx context.Context, tenantID, campaignID uuid.UUID) error
}

// WithProposalActions wires what approval runs.
func WithProposalActions(a ProposalActions) func(*Service) {
	return func(s *Service) { s.actions = a }
}

// SetProposalActions wires them after the services exist.
func (s *Service) SetProposalActions(a ProposalActions) { s.actions = a }

// ProposalInput is a proposal a tool asks for.
type ProposalInput struct {
	TenantID uuid.UUID
	RunID    uuid.UUID
	Tool     string
	Args     map[string]any
	Summary  string
}

func isProposalTool(name string) bool { return slices.Contains(ProposalTools, name) }

// HasProposalTools reports whether a tool list names a proposal tool.
func HasProposalTools(tools []string) bool {
	return slices.ContainsFunc(tools, isProposalTool)
}

// checkProposalTools refuses proposal tools on a plan without Autopilot: Starter keeps read-only
// tools (plan section 4.12).
func (s *Service) checkProposalTools(ctx context.Context, tenantID uuid.UUID, tools []string) error {
	if !HasProposalTools(tools) {
		return nil
	}
	if err := s.checkAutopilot(ctx, tenantID, uuid.Nil, false); err != nil {
		if errors.Is(err, ErrAutopilotNotInPlan) {
			return errProposalToolsNotInPlan{}
		}
		return err
	}
	return nil
}

// errProposalToolsNotInPlan is a plan without Autopilot asking for proposal tools. It is both
// ErrInvalid (an agent save answers 400) and ErrAutopilotNotInPlan (a proposal answers 403).
type errProposalToolsNotInPlan struct{}

func (errProposalToolsNotInPlan) Error() string {
	return "the proposal tools (briefs, scripts, renders, posts and campaigns) need a plan with Autopilot; Starter keeps the read-only tools"
}

func (errProposalToolsNotInPlan) Is(target error) bool {
	return target == ErrInvalid || target == ErrAutopilotNotInPlan
}

// CreateProposal saves a proposal from a running agent's tool call. The run must be running and
// belong to the tenant, the agent must list the tool, the plan must include Autopilot, and every
// id in the arguments must be the tenant's own.
func (s *Service) CreateProposal(ctx context.Context, in ProposalInput) (Proposal, error) {
	if !isProposalTool(in.Tool) {
		return Proposal{}, fmt.Errorf("%w: %q is not a proposal tool", ErrProposalInvalid, in.Tool)
	}
	run, err := s.client.AgentRun.Query().Where(agentrun.ID(in.RunID), agentrun.TenantID(in.TenantID)).Only(ctx)
	if err != nil {
		return Proposal{}, fmt.Errorf("%w: unknown run", ErrProposalInvalid)
	}
	if run.Status != "running" {
		return Proposal{}, fmt.Errorf("%w: the run is not running", ErrProposalInvalid)
	}
	agent, err := s.client.CustomAgent.Get(ctx, run.CustomAgentID)
	if err != nil || agent.TenantID != in.TenantID {
		return Proposal{}, fmt.Errorf("%w: unknown agent", ErrProposalInvalid)
	}
	if !slices.Contains(agent.AllowedTools, in.Tool) {
		return Proposal{}, fmt.Errorf("%w: the agent is not allowed %s", ErrProposalInvalid, in.Tool)
	}
	if err := s.checkProposalTools(ctx, in.TenantID, []string{in.Tool}); err != nil {
		return Proposal{}, err
	}
	if err := s.checkProposalArgs(ctx, in.TenantID, in.Args); err != nil {
		return Proposal{}, err
	}
	perRun := svcconfigInt(ctx, s.client, in.TenantID, KeyProposalMaxPerRun, 5, 1, 20)
	n, err := s.client.AuditLog.Query().Where(auditlog.TenantIDEQ(in.TenantID), auditlog.EventEQ(EventProposal),
		auditlog.SubjectIDEQ(in.RunID)).Count(ctx)
	if err != nil {
		return Proposal{}, err
	}
	if n >= perRun {
		return Proposal{}, fmt.Errorf("%w: this run already made %d proposals", ErrProposalLimit, n)
	}
	return s.saveProposal(ctx, in.TenantID, agent, run.ID, in.Tool, trimRunes(in.Summary, 200), in.Args)
}

// saveProposal writes the pending row, within the business's cap of waiting proposals.
func (s *Service) saveProposal(ctx context.Context, tenantID uuid.UUID, agent *ent.CustomAgent, runID uuid.UUID, tool, summary string, args map[string]any) (Proposal, error) {
	maxPending := svcconfigInt(ctx, s.client, tenantID, KeyProposalMaxPending, 50, 1, 500)
	pending, err := s.client.AuditLog.Query().Where(auditlog.TenantIDEQ(tenantID), auditlog.EventEQ(EventProposal),
		proposalStatus(ProposalPending), auditlog.OccurredAtGTE(time.Now().Add(-30*24*time.Hour))).Count(ctx)
	if err != nil {
		return Proposal{}, err
	}
	if pending >= maxPending {
		return Proposal{}, ErrProposalLimit
	}
	now := time.Now().UTC()
	ttl := svcconfig.Duration(ctx, s.client, tenantID, KeyProposalTTL, 72*time.Hour, time.Hour, 30*24*time.Hour)
	reason, _ := args["reason"].(string)
	p := Proposal{AgentID: agent.ID.String(), AgentName: agent.Name, RunID: runID.String(), Tool: tool, Summary: summary,
		Reason: trimRunes(reason, 300), Args: args, Status: ProposalPending, CreatedAt: now, ExpiresAt: now.Add(ttl)}
	row, err := s.client.AuditLog.Create().SetTenantID(tenantID).SetScope("tenant").SetEvent(EventProposal).
		SetActor("agent:" + agent.ID.String()).SetSubjectType("agent_run").SetSubjectID(runID).SetPayload(p.payload()).
		SetOccurredAt(now).Save(ctx)
	if err != nil {
		return Proposal{}, fmt.Errorf("save proposal: %w", err)
	}
	p.ID = row.ID
	return p, nil
}

// checkProposalArgs makes sure every id a proposal names belongs to the tenant, so an agent can
// never point a proposal at another business's brief, ad or campaign.
func (s *Service) checkProposalArgs(ctx context.Context, tenantID uuid.UUID, args map[string]any) error {
	idOf := func(k string) (uuid.UUID, bool, error) {
		v, ok := args[k]
		if !ok {
			return uuid.Nil, false, nil
		}
		str, _ := v.(string)
		id, err := uuid.Parse(str)
		if err != nil {
			return uuid.Nil, true, fmt.Errorf("%w: %s is not an id", ErrProposalInvalid, k)
		}
		return id, true, nil
	}
	checks := []struct {
		key    string
		exists func(uuid.UUID) (bool, error)
	}{
		{"brief_id", func(id uuid.UUID) (bool, error) {
			return s.client.CreativeBrief.Query().Where(creativebrief.ID(id), creativebrief.TenantID(tenantID)).Exist(ctx)
		}},
		{"version_id", func(id uuid.UUID) (bool, error) {
			return s.client.CreativeVersion.Query().Where(creativeversion.ID(id), creativeversion.TenantID(tenantID)).Exist(ctx)
		}},
		{"campaign_id", func(id uuid.UUID) (bool, error) {
			return s.client.Campaign.Query().Where(campaign.ID(id), campaign.TenantIDEQ(tenantID)).Exist(ctx)
		}},
	}
	for _, c := range checks {
		id, present, err := idOf(c.key)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		ok, err := c.exists(id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: no such %s for this business", ErrProposalInvalid, strings.TrimSuffix(c.key, "_id"))
		}
	}
	return nil
}

// proposalStatus matches rows whose payload status is the given one.
func proposalStatus(status string) predicate.AuditLog {
	return func(s *entsql.Selector) {
		s.Where(sqljson.ValueEQ(auditlog.FieldPayload, status, sqljson.Path("status")))
	}
}

// proposalListLimit bounds one list read.
const proposalListLimit = 50

// ListProposals reads the tenant's proposals, newest first; status "" is every status, and a
// pending one past its expiry is shown as expired.
func (s *Service) ListProposals(ctx context.Context, tenantID uuid.UUID, status string) ([]Proposal, error) {
	q := s.client.AuditLog.Query().Where(auditlog.TenantIDEQ(tenantID), auditlog.EventEQ(EventProposal))
	if status != "" {
		q = q.Where(proposalStatus(status))
	}
	rows, err := q.Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(proposalListLimit).All(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]Proposal, 0, len(rows))
	for _, r := range rows {
		p := proposalOf(r)
		if p.expiredAt(now) {
			if status == ProposalPending {
				continue
			}
			p.Status = ProposalExpired
		}
		out = append(out, p)
	}
	return out, nil
}

// claimProposal moves a proposal from one status to the next only if it still has the first.
func (s *Service) claimProposal(ctx context.Context, row *ent.AuditLog, from string, next Proposal) (bool, error) {
	n, err := s.client.AuditLog.Update().Where(auditlog.IDEQ(row.ID), proposalStatus(from)).SetPayload(next.payload()).Save(ctx)
	return n == 1, err
}

// DecideProposal approves or dismisses a waiting proposal. Approval runs the action (or names the
// screen to finish it on) and records the outcome; an action that fails leaves the proposal
// failed with the reason, and nothing half-done is retried behind the person's back.
func (s *Service) DecideProposal(ctx context.Context, tenantID, id uuid.UUID, approve bool, by *uuid.UUID) (Proposal, error) {
	row, err := s.client.AuditLog.Query().Where(auditlog.IDEQ(id), auditlog.TenantIDEQ(tenantID), auditlog.EventEQ(EventProposal)).Only(ctx)
	if err != nil {
		return Proposal{}, ErrProposalNotFound
	}
	p := proposalOf(row)
	if p.Status != ProposalPending {
		return p, ErrProposalDecided
	}
	now := time.Now().UTC()
	next := p
	next.DecidedAt = &now
	if by != nil {
		next.DecidedBy = by.String()
	}
	if p.expiredAt(now) {
		next.Status = ProposalExpired
		_, _ = s.claimProposal(ctx, row, ProposalPending, next)
		return next, ErrProposalExpired
	}
	if !approve {
		next.Status = ProposalDismissed
		ok, err := s.claimProposal(ctx, row, ProposalPending, next)
		if err != nil {
			return p, err
		}
		if !ok {
			return p, ErrProposalDecided
		}
		return next, nil
	}
	next.Status = ProposalApproving
	ok, err := s.claimProposal(ctx, row, ProposalPending, next)
	if err != nil {
		return p, err
	}
	if !ok {
		return p, ErrProposalDecided
	}
	status, result := s.runProposal(ctx, tenantID, p, by)
	next.Status, next.Result = status, result
	if _, err := s.client.AuditLog.UpdateOneID(row.ID).SetPayload(next.payload()).Save(ctx); err != nil {
		s.logger.Error("proposal outcome not saved", zap.String("proposal", id.String()), zap.Error(err))
	}
	return next, nil
}

// runProposal does an approved proposal's action and returns its status and result.
func (s *Service) runProposal(ctx context.Context, tenantID uuid.UUID, p Proposal, by *uuid.UUID) (string, map[string]any) {
	argID := func(k string) uuid.UUID {
		v, _ := p.Args[k].(string)
		id, _ := uuid.Parse(v)
		return id
	}
	fail := func(err error) (string, map[string]any) {
		s.logger.Warn("approved proposal failed", zap.String("tool", p.Tool), zap.Error(err))
		return ProposalFailed, map[string]any{"message": trimRunes(err.Error(), 300)}
	}
	open := func(path, msg string) (string, map[string]any) {
		return ProposalOpened, map[string]any{"open_path": path, "message": msg}
	}
	switch p.Tool {
	case "generate_ad_brief":
		if s.actions.Brief == nil {
			return open("/studio", "Make the brief in the Studio.")
		}
		briefID, err := s.actions.Brief(ctx, tenantID, by, p.Args)
		if err != nil {
			return fail(err)
		}
		return ProposalDone, map[string]any{"brief_id": briefID.String(), "open_path": "/studio/" + briefID.String(),
			"message": "The brief is in the Studio."}
	case "generate_script":
		briefID := argID("brief_id")
		kind, _ := p.Args["video_kind"].(string)
		if s.actions.Script == nil {
			return open("/studio/"+briefID.String(), "Write the script in the Studio.")
		}
		versionID, err := s.actions.Script(ctx, tenantID, briefID, kind)
		if err != nil {
			return fail(err)
		}
		return ProposalDone, map[string]any{"brief_id": briefID.String(), "version_id": versionID.String(),
			"open_path": "/studio/" + briefID.String(), "message": "The script is being written; it waits in the Studio for your review."}
	case "render_creative", "schedule_publish":
		v, err := s.client.CreativeVersion.Query().Where(creativeversion.ID(argID("version_id")), creativeversion.TenantID(tenantID)).Only(ctx)
		if err != nil {
			return fail(fmt.Errorf("the ad is no longer there"))
		}
		msg := "Check the render's plan and credits in the Studio, then start it there."
		if p.Tool == "schedule_publish" {
			msg = "Pick the pages and the time in the Studio, then post it there."
		}
		return open("/studio/"+v.BriefID.String(), msg)
	case "launch_campaign":
		return open("/campaigns/"+argID("campaign_id").String(), "Launch it from the campaign page, where the budget and funding checks run first.")
	case "pause_campaign":
		id := argID("campaign_id")
		if s.actions.Pause == nil {
			return open("/campaigns/"+id.String(), "Pause it from the campaign page.")
		}
		err := s.actions.Pause(ctx, tenantID, id)
		switch {
		case errors.Is(err, ErrHandOff):
			return open("/campaigns/"+id.String(), "This campaign runs on an ad platform: pause it from the campaign page so the platform stops it too.")
		case err != nil:
			return fail(err)
		}
		return ProposalDone, map[string]any{"open_path": "/campaigns/" + id.String(), "message": "The campaign is paused."}
	case ToolContentCalendar:
		return s.handOffCalendar(ctx, tenantID, p)
	}
	return fail(fmt.Errorf("unknown proposal %q", p.Tool))
}

// BriefInputOf turns an approved generate_ad_brief proposal into the Studio's brief input. The
// brief records which agent proposal it came from.
func BriefInputOf(args map[string]any) creative.BriefInput {
	s := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	title := s("title")
	offering := map[string]any{"name": s("offering_name"), "type": "brand"}
	if t := s("offering_type"); t != "" {
		offering["type"] = t
	}
	in := creative.BriefInput{Title: &title, Offering: offering, Metadata: map[string]any{"created_by": "agent_proposal"}}
	if o := s("objective"); o != "" {
		in.Objective = &o
	}
	if l := s("language"); l != "" {
		in.Language = &l
	}
	if a := s("audience"); a != "" {
		in.Audience = &a
	}
	return in
}

// svcconfigInt reads a whole number setting within [min, max], else fallback.
func svcconfigInt(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string, fallback, min, max int) int {
	var n int
	if _, err := fmt.Sscan(svcconfig.Value(ctx, db, tenantID, key), &n); err == nil && n >= min && n <= max {
		return n
	}
	return fallback
}

func trimRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}
