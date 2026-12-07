package adsetup

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// An account with no conversion at all gets the qualified lead conversion too, on its own (owner,
// 2026-12-07: Hadia's campaign ran with none). One change with Undo, never repeated.
func TestConversionsMadeWhenTheAccountHasNone(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Hadia Test").SetSlug("conv-" + tid.String()[:8]).SetBusinessType("generic").ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeGoogle).SetPlatform("google").SetExternalID("1").
		SetStatus("active").SetDisplayName("Ads").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	f := &fake{reads: map[string]string{"conversion_action": `{}`, "customer": `{"results":[{"customer":{"currencyCode":"USD"}}]}`},
		write: `{"results":[{"resourceName":"customers/1/conversionActions/77"}]}`}
	srv := f.server(t)
	o := &AutoOptimiser{H: &Handler{DB: db, Logger: zap.NewNop()}, Logger: zap.NewNop()}
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	for run := 0; run < 2; run++ {
		a = db.ConnectedAccount.GetX(ctx, a.ID)
		if err := o.conversions(ctx, ads, a); err != nil {
			t.Fatal(err)
		}
	}
	all := strings.Join(f.writes, "\n")
	for _, want := range []string{`"name":"Qualified lead (MarketFlow)"`, `"category":"QUALIFIED_LEAD"`, `"name":"MarketFlow new lead"`, `"name":"MarketFlow booked meeting"`} {
		if !strings.Contains(all, want) {
			t.Errorf("no write with %s", want)
		}
	}
	if len(f.writes) != 3 {
		t.Fatalf("%d writes, want 3 (a second run adds nothing)", len(f.writes))
	}
	a = db.ConnectedAccount.GetX(ctx, a.ID)
	if m, _ := a.Metadata["conversion_actions"].(map[string]any); m["Lead"] == nil || m["NewLead"] == nil || m["Booking"] == nil {
		t.Fatalf("mapping %v", a.Metadata["conversion_actions"])
	}
}
