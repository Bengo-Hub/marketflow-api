package marketingos

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/pagination"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
	"github.com/bengobox/marketflow-api/internal/ent/customagent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// What the marketing team did, so the owner can see who worked on a request and from which figures.
// marketflow-ai runs the team and sends each finished turn here; it is kept as a run of the
// Marketing Manager, beside the runs of the business's own agents.

// teamRunPrefix starts triggered_by of a team turn; the rest is where the request came from.
const teamRunPrefix = "team:"

// Bounds of one stored turn: a list row, never the drafts themselves (those live in the Studio, the
// planner and the chat).
const (
	maxTeamRunSteps = 12
	maxTeamRunNotes = 10
	maxTeamRunText  = 300
)

// teamRunSources are the ways into the team.
var teamRunSources = map[string]bool{"portal": true, "whatsapp": true, "planner": true, "script": true, "ideas": true}

// TeamRunStep is one specialist's part of a turn.
type TeamRunStep struct {
	Member   string `json:"member"`
	Playbook string `json:"playbook,omitempty"`
	Task     string `json:"task,omitempty"`
	// Tools are the lookups whose facts the step worked from.
	Tools []string `json:"tools,omitempty"`
	Error string   `json:"error,omitempty"`
}

// TeamRun is one finished turn of the team.
type TeamRun struct {
	TenantID uuid.UUID `json:"tenant_id"`
	// RunID names the turn at marketflow-ai; the same turn sent twice is kept once.
	RunID  string `json:"run_id"`
	Source string `json:"source"`
	// Request is what was asked, shortened and without phone numbers and e-mail addresses.
	Request string        `json:"request,omitempty"`
	Steps   []TeamRunStep `json:"steps"`
	// Plays are the research plays the writers were given.
	Plays []string `json:"plays,omitempty"`
	// Notes are what the reviewer changed or asked for.
	Notes     []string  `json:"notes,omitempty"`
	Tokens    int       `json:"tokens,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// check bounds a turn and reports what is wrong with it.
func (in *TeamRun) check(now time.Time) error {
	in.RunID = strings.TrimSpace(in.RunID)
	switch {
	case in.TenantID == uuid.Nil || in.RunID == "" || len(in.RunID) > 200:
		return fmt.Errorf("%w: tenant_id and run_id are required", ErrInvalidSettings)
	case !teamRunSources[in.Source]:
		return fmt.Errorf("%w: unknown source %q", ErrInvalidSettings, in.Source)
	case len(in.Steps) == 0:
		return fmt.Errorf("%w: a turn has at least one step", ErrInvalidSettings)
	}
	in.Request = shorten(in.Request, maxTeamRunText)
	in.Steps = in.Steps[:min(len(in.Steps), maxTeamRunSteps)]
	for i := range in.Steps {
		st := &in.Steps[i]
		st.Member, st.Playbook = shorten(st.Member, 60), shorten(st.Playbook, 60)
		st.Task, st.Error = shorten(st.Task, maxTeamRunText), shorten(st.Error, maxTeamRunText)
		st.Tools = shortenAll(st.Tools, 60)
	}
	in.Plays, in.Notes = shortenAll(in.Plays, 80), shortenAll(in.Notes, maxTeamRunText)
	in.Tokens = max(in.Tokens, 0)
	if in.StartedAt.IsZero() || in.StartedAt.After(now) || now.Sub(in.StartedAt) > 24*time.Hour {
		in.StartedAt = now
	}
	return nil
}

// shorten cuts text to n characters.
func shorten(text string, n int) string {
	r := []rune(strings.TrimSpace(text))
	if len(r) <= n {
		return string(r)
	}
	return strings.TrimSpace(string(r[:n-3])) + "..."
}

func shortenAll(list []string, n int) []string {
	list = list[:min(len(list), maxTeamRunNotes)]
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s = shorten(s, n); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// managerID is the row that stands for the business's Marketing Manager. A business that never
// changed its manager has none; it is made here, as the default one.
func (s *Service) managerID(ctx context.Context, tenantID uuid.UUID) (uuid.UUID, error) {
	find := func() (uuid.UUID, error) {
		return s.db.CustomAgent.Query().Where(customagent.TenantID(tenantID), func(sel *sql.Selector) {
			sel.Where(sql.And(
				sqljson.ValueEQ(customagent.FieldMetadata, KindTeamMember, sqljson.Path("kind")),
				sqljson.ValueEQ(customagent.FieldMetadata, "manager", sqljson.Path("key")),
			))
		}).Order(ent.Asc(customagent.FieldCreatedAt), ent.Asc(customagent.FieldID)).FirstID(ctx)
	}
	id, err := find()
	if !ent.IsNotFound(err) {
		return id, err
	}
	if _, err := s.db.Tenant.Get(ctx, tenantID); err != nil {
		return uuid.Nil, err
	}
	if _, err := s.UpsertTeamMember(ctx, tenantID, MemberOverride{Key: "manager", SetBy: SetByTeamSetup}); err != nil {
		return uuid.Nil, err
	}
	return find()
}

// KeepTeamRun stores one finished turn, once. It is failed only when every step failed.
func (s *Service) KeepTeamRun(ctx context.Context, in TeamRun) error {
	now := time.Now().UTC()
	if err := in.check(now); err != nil {
		return err
	}
	managerID, err := s.managerID(ctx, in.TenantID)
	if err != nil {
		return err
	}
	status, tools, broken := "completed", 0, 0
	for _, st := range in.Steps {
		tools += len(st.Tools)
		if st.Error != "" {
			broken++
		}
	}
	c := s.db.AgentRun.Create().
		SetID(uuid.NewSHA1(in.TenantID, []byte(teamRunPrefix+in.RunID))).
		SetTenantID(in.TenantID).SetCustomAgentID(managerID).SetTriggeredBy(teamRunPrefix + in.Source).
		SetTriggerPayload(map[string]any{"request": in.Request}).
		SetTrace(map[string]any{"steps": in.Steps, "plays": in.Plays, "notes": in.Notes}).
		SetTotalTokens(in.Tokens).SetToolCallsN(tools).SetStartedAt(in.StartedAt).SetFinishedAt(now)
	if broken == len(in.Steps) {
		status = "failed"
		c.SetErrorMessage(in.Steps[0].Error)
	}
	return c.SetStatus(status).OnConflictColumns(agentrun.FieldID).Ignore().Exec(ctx)
}

// TeamRuns lists the team's turns, newest first.
func (s *Service) TeamRuns(ctx context.Context, tenantID uuid.UUID, limit, offset int) ([]*ent.AgentRun, int, error) {
	q := s.db.AgentRun.Query().Where(agentrun.TenantID(tenantID), agentrun.TriggeredByHasPrefix(teamRunPrefix))
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Order(ent.Desc(agentrun.FieldStartedAt), ent.Desc(agentrun.FieldID)).Limit(limit).Offset(offset).All(ctx)
	return rows, total, err
}

// InternalKeepTeamRun handles POST /api/v1/internal/os/team/runs (service key only): marketflow-ai
// sends each finished team turn.
func (h *Handler) InternalKeepTeamRun(w http.ResponseWriter, r *http.Request) {
	var in TeamRun
	if err := httpapi.DecodeJSON(r, &in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	if err := h.svc.KeepTeamRun(r.Context(), in); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListTeamRuns handles GET /api/v1/agents/team/runs: what the marketing team worked on, with who took
// part, the figures they looked up and what the reviewer said. For the owner and admins.
// @Summary List what the marketing team worked on
// @Tags Marketing OS
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param page query int false "Page"
// @Param limit query int false "Page size"
// @Success 200 {object} map[string]interface{}
// @Failure 403 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /agents/team/runs [get]
func (h *Handler) ListTeamRuns(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok || !h.manager(w, r, tid) {
		return
	}
	p := pagination.Parse(r)
	rows, total, err := h.svc.TeamRuns(r.Context(), tid, p.Limit, p.Offset)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, pagination.NewResponse(rows, total, p))
}
