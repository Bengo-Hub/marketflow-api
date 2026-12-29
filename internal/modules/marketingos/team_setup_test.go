package marketingos

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// The setup switches nobody off, never touches the owner's own choice, says First once, and brings
// back a member an older setup switched off.
func TestSetupTeamOnDB(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	s := NewService(db, nil, zap.NewNop()).WithWebPresence(func(context.Context, uuid.UUID) (bool, bool) { return false, true })

	// The owner switched the research analyst off by hand before any setup.
	if _, err := s.UpsertTeamMember(ctx, tid, MemberOverride{Key: "research_analyst", Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if done, err := s.TeamSetupDone(ctx, tid); err != nil || done {
		t.Fatalf("no setup yet: done=%t err=%v", done, err)
	}
	first, err := s.SetupTeam(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	// only_first refuses from now on (handler.setup reads this).
	if done, err := s.TeamSetupDone(ctx, tid); err != nil || !done {
		t.Fatalf("first setup recorded: done=%t err=%v", done, err)
	}
	if f := fitOf(first.Members, "seo_specialist"); !first.First || !f.Enabled || f.Changed || len(f.Limits) == 0 {
		t.Fatalf("the first setup leaves SEO on and says what it waits for: %+v", first)
	}
	if r := fitOf(first.Members, "research_analyst"); !r.OwnerSet || r.Enabled {
		t.Fatalf("the owner's choice is kept and reported: %+v", r)
	}
	if o := overridesByKey(t, s, tid); len(o) != 1 || o["research_analyst"].SetBy != "" {
		t.Fatalf("the setup changes nobody: %+v", o)
	}

	// A member the setup of before 2026-12-29 switched off comes back on at the next review.
	if _, err := s.UpsertTeamMember(ctx, tid, MemberOverride{Key: "seo_specialist", Disabled: true, SetBy: SetByTeamSetup}); err != nil {
		t.Fatal(err)
	}
	again, err := s.SetupTeam(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if again.First || !fitOf(again.Members, "seo_specialist").Enabled || !fitOf(again.Members, "seo_specialist").Changed {
		t.Fatalf("review restores SEO: %+v", again)
	}
	if overridesByKey(t, s, tid)["research_analyst"].Disabled != true {
		t.Fatal("a review never undoes the owner's choice")
	}

	// A review with nothing new changes nothing.
	still, _ := s.SetupTeam(ctx, tid)
	for _, m := range still.Members {
		if m.Changed {
			t.Fatalf("nothing changed, nothing reported as changed: %+v", m)
		}
	}
}

func overridesByKey(t *testing.T, s *Service, tid uuid.UUID) map[string]MemberOverride {
	t.Helper()
	list, err := s.TeamOverrides(context.Background(), tid)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]MemberOverride{}
	for _, o := range list {
		out[o.Key] = o
	}
	return out
}

func fitOf(fits []MemberFit, key string) MemberFit {
	for _, f := range fits {
		if f.Key == key {
			return f
		}
	}
	return MemberFit{}
}

// A new business with nothing connected has the whole team on, and each member that has nothing to
// work with yet says what it waits for.
func TestFitTeamNewBusiness(t *testing.T) {
	fits := fitTeam(TeamFacts{WebsiteKnown: true})
	if len(fits) != len(teamKeys) {
		t.Fatalf("every default member is reported: %d", len(fits))
	}
	for _, f := range fits {
		if !f.Enabled || f.Reason != "" {
			t.Fatalf("%s stays on: %+v", f.Key, f)
		}
	}
	for _, k := range []string{"seo_specialist", "sales_rep", "ads_specialist", "strategist"} {
		if len(fitOf(fits, k).Limits) == 0 {
			t.Fatalf("what the %s waits for is said as a limit", k)
		}
	}
}

// An unknown website is no limit for the SEO specialist, and a business with what each member needs
// has no limits at all.
func TestFitTeamComplete(t *testing.T) {
	if len(fitOf(fitTeam(TeamFacts{WebsiteKnown: false}), "seo_specialist").Limits) != 0 {
		t.Fatal("a website that could not be read says nothing about SEO")
	}
	all := TeamFacts{Website: true, WebsiteKnown: true, WhatsApp: true, SocialPages: true, AdAccount: true, PaidAdsPlan: true,
		LeadCapture: true, Offerings: true, BrandContext: true, Competitors: true}
	for _, f := range fitTeam(all) {
		if !f.Enabled || len(f.Limits) > 0 {
			t.Fatalf("%s should be on with no limits: %+v", f.Key, f)
		}
	}
	if f := fitOf(fitTeam(TeamFacts{AdAccount: true}), "ads_specialist"); len(f.Limits) != 1 || f.Limits[0] == "" {
		t.Fatalf("an ad account without the plan feature names the plan: %+v", f)
	}
}
