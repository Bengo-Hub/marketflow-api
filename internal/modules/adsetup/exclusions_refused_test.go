package adsetup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Categories Google will not exclude (INVALID_MOBILE_APP_CATEGORY) are remembered and never sent
// again, a run where every category left is refused is not an error, and nothing is returned that
// would pause the account's other optimisations (owner, 2026-12-01).
func TestExclusionsRememberRefusedCategories(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Exclusions Test").SetSlug("ex-" + tid.String()[:8]).SetBusinessType("saas").ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").SetStatus("active").
		SetDisplayName("Test Ads").SaveX(ctx)
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyExclusions).SetConfigValue("app:69500").ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	// Google refuses the only category left (an empty result at its index), as for 69500 on the
	// Codevertex account on 2026-11-30.
	f := &fake{reads: autoReads(), write: `{"results":[{}],` +
		`"partialFailureError":{"message":"Mobile app category is invalid. (INVALID_MOBILE_APP_CATEGORY)"}}`}
	srv := f.server(t)
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop(), Now: func() time.Time { return clock }}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}

	if err := o.exclusions(ctx, ads, a, false); err != nil {
		t.Fatalf("an all-refused batch is not an error: %v", err)
	}
	a = db.ConnectedAccount.GetX(ctx, a.ID)
	if got := strsOf(a.Metadata[metaExclusionsRefused]); len(got) != 1 || got[0] != "app:69500" {
		t.Fatalf("refused list = %v, want [app:69500]", got)
	}
	if rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), payloadIs("key", KindExclusions+":app:69500")).AllX(ctx); len(rows) != 1 ||
		changeOf(rows[0]).Status != ChangeResolved {
		t.Fatalf("all-refused record: %+v", rows)
	}

	// Next run, with an owner retry: the refused category is never sent again.
	n := len(f.writes)
	_ = o.exclusions(ctx, ads, a, true)
	for _, w := range f.writes[n:] {
		if strings.Contains(w, "mobileAppCategoryConstants/69500") {
			t.Fatalf("a refused category was sent again: %s", w)
		}
	}

	// A transport failure is logged on its card and still returns nil (the run carries on).
	db.ServiceConfig.Update().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).SetConfigValue("app:60012").ExecX(ctx)
	f.fail = map[string]string{"customerNegativeCriteria:mutate": `{"error":{"code":500,"message":"backend error"}}`}
	if err := o.exclusions(ctx, ads, a, true); err != nil {
		t.Fatalf("a failed exclusion must not pause the run: %v", err)
	}
}

// Google's budget raise uses the budget card's whole-campaign rule when it is wired: a refusal
// becomes a CapError with the rule's words, a check that could not run is a plain error, and an
// allowed raise takes Google's amount.
func TestBudgetTargetUsesWholeCampaignRule(t *testing.T) {
	ctx := context.Background()
	r := google.Recommendation{CampaignID: "7", RecommendedBudgetMicros: 15_000_000, CurrentBudgetMicros: 8_000_000}
	acc := &ent.ConnectedAccount{ID: uuid.New(), TenantID: uuid.New(), Metadata: map[string]any{"currency": "USD"}}
	var asked float64
	o := &AutoOptimiser{H: &Handler{Logger: zap.NewNop(), RaiseCheck: func(_ context.Context, _ uuid.UUID, _ string, campaign string, daily float64) (string, error) {
		asked = daily
		if campaign != "7" {
			t.Errorf("campaign %s", campaign)
		}
		return "This lets the campaign spend up to USD 450, over your Run ads cap of USD 300.", nil
	}}}
	_, _, err := o.budgetTarget(ctx, acc, r)
	var ce *CapError
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, "Run ads cap") || asked != 15 {
		t.Fatalf("refusal: err=%v asked=%v", err, asked)
	}
	o.H.RaiseCheck = func(context.Context, uuid.UUID, string, string, float64) (string, error) {
		return "", errors.New("read failed")
	}
	if _, _, err := o.budgetTarget(ctx, acc, r); err == nil || errors.As(err, &ce) {
		t.Fatalf("a failed check must be a plain error, got %v", err)
	}
	o.H.RaiseCheck = func(context.Context, uuid.UUID, string, string, float64) (string, error) { return "", nil }
	if target, _, err := o.budgetTarget(ctx, acc, r); err != nil || target != 15_000_000 {
		t.Fatalf("allowed raise: target=%d err=%v", target, err)
	}
}
