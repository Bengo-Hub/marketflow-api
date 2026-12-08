package adsetup

import (
	"context"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// TikTok gets steps with a link into the right advertiser, once each, Smart Creative only while
// the business keeps it on; Dismiss keeps a step away and nothing else is offered.
func TestTikTokSteps(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("TT").SetSlug("tt-" + tid.String()[:8]).ExecX(ctx)
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeTikTok).SetPlatform("tiktok").SetExternalID("7001").
		SetStatus("active").SetDisplayName("TikTok Ads").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.Tenant.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("id", tid)) }).Exec(ctx)
	})
	h := &Handler{DB: db, Logger: zap.NewNop(), Gate: gateWith()}
	o := &AutoOptimiser{H: h, Logger: zap.NewNop()}
	h.Auto = o
	if err := o.RunAccount(ctx, a); err != nil || len(metaChanges(t, db, ctx, a)) != 0 {
		t.Fatalf("ran without the plan: %v", err)
	}
	h.Gate = gateWith(adtier.AutoOptimise)
	if err := svcconfig.SetTenant(ctx, db, tid, KeyTikTokSmart, "off", "test"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := o.RunAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got := metaChanges(t, db, ctx, a)
	b := got["tiktok_step:budget_manager"]
	if len(got) != 1 || b.Status != ChangeManual || b.Platform != "tiktok" || len(b.Steps) != 3 || !strings.Contains(b.Links[0].URL, "aadvid=7001") {
		t.Fatalf("steps %+v", got)
	}
	_ = svcconfig.SetTenant(ctx, db, tid, KeyTikTokSmart, "on", "test")
	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got := metaChanges(t, db, ctx, a); got["tiktok_step:smart_creative"].Status != ChangeManual || len(got) != 2 {
		t.Fatalf("smart creative %+v", got)
	}
	row := db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", "tiktok_step:budget_manager")).OnlyX(ctx)
	if _, err := h.Decide(ctx, tid, row.ID, "approve", ""); err == nil {
		t.Fatal("a TikTok step was approved")
	}
	if c, err := h.Decide(ctx, tid, row.ID, "dismiss", ""); err != nil || c.Status != ChangeDismissed {
		t.Fatalf("dismiss %+v %v", c, err)
	}
	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if n := db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID)).CountX(ctx); n != 2 {
		t.Fatalf("a dismissed step came back: %d", n)
	}
}
