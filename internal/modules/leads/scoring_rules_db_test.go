package leads

import (
	"context"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/platform/leadscoring"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Lead scoring is shared config (owner, 2026-12-02): a tenant without rules of its own scores with
// the inherited ruleset; its own row of leads.scoring.rules replaces it; the new fields and tests
// (phone, gclid, utm_medium, exists, in) score Martin's kind of lead, a booked call from a Google ad.
func TestScoringUsesTheTenantsRulesetAndNewFields(t *testing.T) {
	svc, client := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedLeadsTenant(t, client)
	t.Cleanup(func() {
		_, _ = client.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
	})

	if _, inherited, err := svc.EffectiveRules(ctx, tid); err != nil || !inherited {
		t.Fatalf("a tenant without its own rules inherits: %v %v", inherited, err)
	}
	rules := `{"rules":[` +
		`{"name":"Booked","conditions":{"field":"source","op":"eq","value":"booking"},"score_delta":35},` +
		`{"name":"Phone","conditions":{"field":"phone","op":"exists"},"score_delta":15},` +
		`{"name":"Email","conditions":{"field":"email","op":"exists"},"score_delta":10},` +
		`{"name":"Google click","conditions":{"field":"gclid","op":"exists"},"score_delta":10},` +
		`{"name":"Paid","conditions":{"field":"utm_medium","op":"in","value":["cpc","paid_social"]},"score_delta":10},` +
		`{"name":"No phone","conditions":{"field":"phone","op":"missing"},"score_delta":-5}]}`
	if err := svcconfig.SetTenant(ctx, client, tid, leadscoring.Key, rules, "test"); err != nil {
		t.Fatal(err)
	}
	got, inherited, err := svc.EffectiveRules(ctx, tid)
	if err != nil || inherited || len(got) != 6 {
		t.Fatalf("own ruleset: %d rules, inherited %v, %v", len(got), inherited, err)
	}

	medium := "cpc"
	l, err := client.Lead.Create().SetTenantID(tid).SetSource("booking").SetLeadType("customer").SetStatus("qualified").
		SetEmail("martin@example.com").SetPhone("0712345678").SetUtmMedium(medium).
		SetMetadata(map[string]any{"gclid": "Cj0KCQ"}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scored, err := svc.RecalculateScore(ctx, tid, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scored.Score != 80 {
		t.Fatalf("a booked Google ad lead with both contact details scores 80, got %d (%v)", scored.Score, scored.AiScoreBreakdown)
	}
	// Reaching the qualified mark is announced once, however often the lead is scored again.
	if _, err := svc.RecalculateScore(ctx, tid, l.ID); err != nil {
		t.Fatal(err)
	}
	if n := outboxTypes(t, client, tid)[LeadQualifiedEvent]; n != 1 {
		t.Fatalf("%d qualified events, want 1", n)
	}
	quiet, err := client.Lead.Create().SetTenantID(tid).SetSource("booking").SetLeadType("customer").SetStatus("new").
		SetEmail("old@example.com").SetPhone("0712345679").SetUtmMedium(medium).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := svc.RecalculateScoreQuietly(ctx, tid, quiet.ID); err != nil || s.Score != 70 {
		t.Fatalf("quiet rescore: %+v %v", s, err)
	}
	if n := outboxTypes(t, client, tid)[LeadQualifiedEvent]; n != 1 {
		t.Fatalf("a rescore in bulk announced a lead (%d events)", n)
	}
	bare, _ := client.Lead.Create().SetTenantID(tid).SetSource("website_contact").SetLeadType("customer").SetStatus("new").
		SetEmail("x@example.com").Save(ctx)
	if s, _ := svc.RecalculateScore(ctx, tid, bare.ID); s == nil || s.Score != 5 {
		t.Fatalf("an email-only website lead scores 10-5=5, got %+v", s)
	}

	// Rule rows of its own (made before rules were shared config) still win.
	row, err := client.LeadScoringRule.Create().SetTenantID(tid).SetName("Own").SetScoreDelta(50).
		SetConditions(map[string]any{"field": "source", "op": "eq", "value": "booking"}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.LeadScoringRule.DeleteOne(row).Exec(ctx) })
	if s, _ := svc.RecalculateScore(ctx, tid, l.ID); s == nil || s.Score != 50 {
		t.Fatalf("own rule rows win: %+v", s)
	}
	var _ *ent.Lead = scored
}
