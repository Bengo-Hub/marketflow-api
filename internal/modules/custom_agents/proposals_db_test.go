package custom_agents

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/customagent"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"
)

func proposalsDB(t *testing.T) (*ent.Client, uuid.UUID) {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testCustomAgentsPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	ctx := context.Background()
	tid := uuid.New()
	if _, err := db.Tenant.Create().SetID(tid).SetName("P " + tid.String()).SetSlug("p-" + tid.String()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.AgentRun.Delete().Where(agentrun.TenantID(tid)).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.CustomAgent.Delete().Where(customagent.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
		_ = db.Close()
	})
	return db, tid
}

func planWith(has bool) func(*Service) {
	return WithAutopilotPlan(func(context.Context, string, string) (bool, bool) { return has, true },
		func(context.Context, string, string) (int, bool, bool) { return 3, true, true })
}

func TestProposalLifecycle(t *testing.T) {
	db, tid := proposalsDB(t)
	ctx := context.Background()
	agent, err := db.CustomAgent.Create().SetTenantID(tid).SetName("Watcher").SetTriggerType("manual").
		SetAllowedTools([]string{"get_campaign_insights", "pause_campaign"}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run, err := db.AgentRun.Create().SetTenantID(tid).SetCustomAgentID(agent.ID).SetTriggeredBy("schedule").
		SetTriggerPayload(map[string]any{}).SetStatus("running").SetTrace(map[string]any{}).SetTotalTokens(0).
		SetToolCallsN(0).SetStartedAt(time.Now()).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	camp, err := db.Campaign.Create().SetTenantID(tid).SetName("Leads").SetPlatform("manual").SetStatus("active").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	paused := 0
	svc := NewService(db, zap.NewNop(), planWith(true), WithProposalActions(ProposalActions{
		Pause: func(_ context.Context, tenantID, id uuid.UUID) error {
			if tenantID != tid || id != camp.ID {
				t.Errorf("paused %s of %s", id, tenantID)
			}
			paused++
			return nil
		},
	}))
	in := ProposalInput{TenantID: tid, RunID: run.ID, Tool: "pause_campaign", Summary: "Pause a campaign",
		Args: map[string]any{"campaign_id": camp.ID.String(), "reason": "cost per lead doubled"}}

	// Another business's campaign, a tool the agent does not list and an unknown tool are refused.
	bad := in
	bad.Args = map[string]any{"campaign_id": uuid.NewString()}
	if _, err := svc.CreateProposal(ctx, bad); !errors.Is(err, ErrProposalInvalid) {
		t.Fatalf("foreign campaign: %v", err)
	}
	bad = in
	bad.Tool = "launch_campaign"
	if _, err := svc.CreateProposal(ctx, bad); !errors.Is(err, ErrProposalInvalid) {
		t.Fatalf("tool not allowed: %v", err)
	}
	bad.Tool = "delete_everything"
	if _, err := svc.CreateProposal(ctx, bad); !errors.Is(err, ErrProposalInvalid) {
		t.Fatalf("unknown tool: %v", err)
	}
	// A plan without Autopilot keeps read-only tools.
	starter := NewService(db, zap.NewNop(), planWith(false))
	if _, err := starter.CreateProposal(ctx, in); !errors.Is(err, ErrAutopilotNotInPlan) {
		t.Fatalf("starter plan: %v", err)
	}

	p, err := svc.CreateProposal(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != ProposalPending || p.Reason != "cost per lead doubled" || paused != 0 {
		t.Fatalf("created %+v paused=%d", p, paused)
	}
	list, err := svc.ListProposals(ctx, tid, ProposalPending)
	if err != nil || len(list) != 1 || list[0].ID != p.ID {
		t.Fatalf("list %v %v", list, err)
	}
	by := uuid.New()
	done, err := svc.DecideProposal(ctx, tid, p.ID, true, &by)
	if err != nil || done.Status != ProposalDone || paused != 1 || done.DecidedBy != by.String() {
		t.Fatalf("approve %+v %v paused=%d", done, err, paused)
	}
	if _, err := svc.DecideProposal(ctx, tid, p.ID, true, &by); !errors.Is(err, ErrProposalDecided) {
		t.Fatalf("second approve: %v", err)
	}
	if paused != 1 {
		t.Fatalf("paused twice")
	}

	// A finished run cannot add proposals.
	if _, err := db.AgentRun.UpdateOneID(run.ID).SetStatus("completed").Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateProposal(ctx, in); !errors.Is(err, ErrProposalInvalid) {
		t.Fatalf("finished run: %v", err)
	}
}

func TestProposalExpiresAndDismisses(t *testing.T) {
	db, tid := proposalsDB(t)
	ctx := context.Background()
	agent, _ := db.CustomAgent.Create().SetTenantID(tid).SetName("A").SetTriggerType("manual").Save(ctx)
	svc := NewService(db, zap.NewNop(), planWith(true))
	runID := uuid.New()
	old, err := svc.saveProposal(ctx, tid, agent, runID, "launch_campaign", "Launch", map[string]any{"campaign_id": uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	row, _ := db.AuditLog.Get(ctx, old.ID)
	old.ExpiresAt = time.Now().Add(-time.Minute)
	if _, err := db.AuditLog.UpdateOneID(row.ID).SetPayload(old.payload()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DecideProposal(ctx, tid, old.ID, true, nil); !errors.Is(err, ErrProposalExpired) {
		t.Fatalf("expired: %v", err)
	}
	fresh, _ := svc.saveProposal(ctx, tid, agent, runID, "launch_campaign", "Launch", map[string]any{"campaign_id": uuid.NewString()})
	got, err := svc.DecideProposal(ctx, tid, fresh.ID, false, nil)
	if err != nil || got.Status != ProposalDismissed {
		t.Fatalf("dismiss %+v %v", got, err)
	}
	// Another business cannot see or decide it.
	if _, err := svc.DecideProposal(ctx, uuid.New(), fresh.ID, true, nil); !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("other tenant: %v", err)
	}
}

func TestCalendarHandOffMakesCappedRuns(t *testing.T) {
	db, tid := proposalsDB(t)
	ctx := context.Background()
	auto, err := db.CustomAgent.Create().SetTenantID(tid).SetName("Ads").SetTriggerType("schedule").SetIsActive(true).
		SetMetadata(map[string]any{"kind": KindAdAutopilot}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	planner, _ := db.CustomAgent.Create().SetTenantID(tid).SetName("Planner").SetTriggerType("schedule").
		SetMetadata(map[string]any{"kind": KindContentPlanner}).Save(ctx)
	svc := NewService(db, zap.NewNop(), planWith(true))
	if got := svc.PlannerHandoff(ctx, tid, PlannerConfig{}); got == nil || got.ID != auto.ID {
		t.Fatalf("hand-off %v", got)
	}
	items := []any{}
	for i := 0; i < 5; i++ {
		items = append(items, map[string]any{"day": "Mon", "hook": "h", "offering": "Python", "ad_candidate": true})
	}
	items = append(items, map[string]any{"day": "Tue", "hook": "tip", "ad_candidate": false})
	p, err := svc.SaveCalendarProposal(ctx, planner, uuid.New(), "2026-12-07", map[string]any{"items": items}, auto)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := db.AgentRun.Query().Where(agentrun.CustomAgentID(auto.ID)).Count(ctx); n != 0 {
		t.Fatalf("%d runs before approval", n)
	}
	by := uuid.New()
	got, err := svc.DecideProposal(ctx, tid, p.ID, true, &by)
	if err != nil || got.Status != ProposalDone {
		t.Fatalf("approve %+v %v", got, err)
	}
	n, _ := db.AgentRun.Query().Where(agentrun.CustomAgentID(auto.ID), agentrun.TriggeredBy("planner")).Count(ctx)
	if n != 3 {
		t.Fatalf("%d hand-off runs, want the default cap of 3", n)
	}
}
