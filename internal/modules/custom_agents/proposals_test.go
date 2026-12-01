package custom_agents

import (
	"errors"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/google/uuid"
)

func TestHasProposalTools(t *testing.T) {
	if HasProposalTools([]string{"kb_search", "get_campaign_insights"}) {
		t.Fatal("read-only tools are not proposal tools")
	}
	if !HasProposalTools([]string{"kb_search", "schedule_publish"}) {
		t.Fatal("schedule_publish is a proposal tool")
	}
}

func TestProposalPayloadRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	p := Proposal{AgentID: "a", AgentName: "Ads", RunID: "r", Tool: "launch_campaign", Summary: "Launch", Reason: "why",
		Args: map[string]any{"campaign_id": "c"}, Status: ProposalPending, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	got := proposalOf(&ent.AuditLog{ID: uuid.New(), Payload: p.payload()})
	if got.Tool != p.Tool || got.Reason != "why" || !got.ExpiresAt.Equal(p.ExpiresAt) || got.Args["campaign_id"] != "c" {
		t.Fatalf("got %+v", got)
	}
	if got.expiredAt(now) || !got.expiredAt(now.Add(2*time.Hour)) {
		t.Fatal("expiry")
	}
}

func TestBriefInputOf(t *testing.T) {
	in := BriefInputOf(map[string]any{"title": " Python ", "offering_name": "Python for kids", "offering_type": "course",
		"objective": "leads", "language": "sw"})
	if *in.Title != "Python" || in.Offering["name"] != "Python for kids" || in.Offering["type"] != "course" ||
		*in.Objective != "leads" || *in.Language != "sw" || in.Audience != nil {
		t.Fatalf("got %+v", in)
	}
	if in.Metadata["created_by"] != "agent_proposal" {
		t.Fatal("the brief must say it came from a proposal")
	}
}

func TestPlannerConfigValidate(t *testing.T) {
	c := PlannerConfig{Weekday: 1, Platforms: []string{" Facebook ", "tiktok"}}
	if err := c.Validate(); err != nil || c.Time != "08:00" || c.Platforms[0] != "facebook" {
		t.Fatalf("got %+v %v", c, err)
	}
	for _, bad := range []PlannerConfig{{Weekday: 7}, {Time: "25:00"}, {HandoffAgentID: "x"}, {Platforms: []string{"myspace"}}} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

func TestCalendarAdItemsAndOfferingByName(t *testing.T) {
	cal := map[string]any{"items": []any{
		map[string]any{"hook": "a", "ad_candidate": true, "offering": "Python"},
		map[string]any{"hook": "b", "ad_candidate": false},
		"junk",
	}}
	if got := calendarAdItems(cal); len(got) != 1 || got[0]["hook"] != "a" {
		t.Fatalf("got %v", got)
	}
	offs := []map[string]any{{"name": "Robotics"}, {"name": "Python ", "source_id": "1"}}
	if o := OfferingByName(offs, "python"); o == nil || o["source_id"] != "1" {
		t.Fatalf("got %v", o)
	}
	if OfferingByName(offs, "") != nil || OfferingByName(offs, "Java") != nil {
		t.Fatal("no match must be nil")
	}
}

func TestReadPlanner(t *testing.T) {
	a := &ent.CustomAgent{Metadata: map[string]any{"kind": KindContentPlanner, "planner": map[string]any{"weekday": float64(1), "time": "07:30"}}}
	cfg, ok := ReadPlanner(a)
	if !ok || cfg.Weekday != 1 || cfg.Time != "07:30" {
		t.Fatalf("got %+v %v", cfg, ok)
	}
	if IsContentPlanner(&ent.CustomAgent{Metadata: map[string]any{"kind": KindAdAutopilot}}) {
		t.Fatal("an ad autopilot is not a planner")
	}
}
