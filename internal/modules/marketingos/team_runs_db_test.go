package marketingos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
)

func TestTeamRunsAreKeptOnce(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	t.Cleanup(func() { _, _ = db.AgentRun.Delete().Where(agentrun.TenantID(tid)).Exec(ctx) })
	s := NewService(db, nil, zap.NewNop())
	turn := TeamRun{TenantID: tid, RunID: "r1", Source: "portal", Request: strings.Repeat("why ", 200), Tokens: 42,
		StartedAt: time.Now().Add(-time.Minute),
		Steps: []TeamRunStep{{Member: "performance_analyst", Playbook: "weekly-report", Tools: []string{"get_results", ""}},
			{Member: "content_creator", Error: "no answer"}}}

	gone := turn
	gone.TenantID = uuid.New()
	if err := s.KeepTeamRun(ctx, gone); !ent.IsNotFound(err) {
		t.Fatalf("no such business: %v", err)
	}
	for range 2 {
		if err := s.KeepTeamRun(ctx, turn); err != nil {
			t.Fatal(err)
		}
	}
	turn.RunID, turn.Source, turn.Steps = "r2", "script", []TeamRunStep{{Member: "content_creator", Error: "no answer"}}
	turn.StartedAt = time.Now()
	if err := s.KeepTeamRun(ctx, turn); err != nil {
		t.Fatal(err)
	}
	rows, total, err := s.TeamRuns(ctx, tid, 20, 0)
	if err != nil || total != 2 || len(rows) != 2 {
		t.Fatalf("each turn once: %d %v", total, err)
	}
	if rows[0].TriggeredBy != "team:script" || rows[0].Status != "failed" || rows[0].ErrorMessage == nil {
		t.Fatalf("newest first, failed when nobody finished: %+v", rows[0])
	}
	old := rows[1]
	steps, _ := old.Trace["steps"].([]any)
	if old.Status != "completed" || old.TotalTokens != 42 || old.ToolCallsN != 1 || len(steps) != 2 {
		t.Fatalf("%+v", old)
	}
	if req, _ := old.TriggerPayload["request"].(string); len([]rune(req)) > maxTeamRunText || !strings.HasSuffix(req, "...") {
		t.Fatalf("shortened: %q", req)
	}
	team, err := s.TeamOverrides(ctx, tid)
	if err != nil || len(team) != 1 || team[0].Key != "manager" || team[0].Name != "" || team[0].Disabled {
		t.Fatalf("the manager stays the default one: %+v %v", team, err)
	}
	if other, total, _ := s.TeamRuns(ctx, seedTenant(t, db), 20, 0); total != 0 || other == nil {
		t.Fatal("another business sees nothing")
	}
}

func TestTeamRunCheck(t *testing.T) {
	now := time.Now()
	step := []TeamRunStep{{Member: "strategist"}}
	for name, in := range map[string]TeamRun{
		"no tenant":      {RunID: "r", Source: "portal", Steps: step},
		"no name":        {TenantID: uuid.New(), Source: "portal", Steps: step},
		"unknown source": {TenantID: uuid.New(), RunID: "r", Source: "elsewhere", Steps: step},
		"nobody worked":  {TenantID: uuid.New(), RunID: "r", Source: "portal"},
	} {
		if err := in.check(now); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	in := TeamRun{TenantID: uuid.New(), RunID: "r", Source: "ideas", Steps: make([]TeamRunStep, 40), StartedAt: now.Add(time.Hour), Tokens: -1}
	if err := in.check(now); err != nil || len(in.Steps) != maxTeamRunSteps || !in.StartedAt.Equal(now) || in.Tokens != 0 {
		t.Fatalf("bounded: %+v %v", in, err)
	}
}

func TestTeamRunRoutes(t *testing.T) {
	h := NewHandler(NewService(nil, nil, zap.NewNop()), zap.NewNop())
	h.CanManage = func(context.Context, uuid.UUID) bool { return false }
	r := httptest.NewRequest(http.MethodGet, "/agents/team/runs", http.NoBody)
	r.Header.Set("X-Tenant-ID", uuid.NewString())
	w := httptest.NewRecorder()
	if h.ListTeamRuns(w, r); w.Code != http.StatusForbidden {
		t.Fatalf("only the owner and admins: %d", w.Code)
	}
	for body, want := range map[string]int{"{": http.StatusBadRequest, `{"run_id":"r"}`: http.StatusBadRequest} {
		w = httptest.NewRecorder()
		if h.InternalKeepTeamRun(w, httptest.NewRequest(http.MethodPost, "/os/team/runs", strings.NewReader(body))); w.Code != want {
			t.Fatalf("%s: %d", body, w.Code)
		}
	}
}
