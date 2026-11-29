package funnels

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/funnel"
)

// The funnels list searches name or slug (every word must match), keeps the status filter and
// returns the full total with a short page.
func TestListSearch(t *testing.T) {
	db := openRetentionDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("FS " + tid.String()).SetSlug("fs-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Funnel.Delete().Where(funnel.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	suffix := tid.String()[:8]
	db.Funnel.Create().SetTenantID(tid).SetName("Aloe Gel Offer").SetSlug("aloe-gel-" + suffix).ExecX(ctx)
	db.Funnel.Create().SetTenantID(tid).SetName("Spring promo").SetSlug("spring-aloe-" + suffix).SetStatus("published").ExecX(ctx)
	db.Funnel.Create().SetTenantID(tid).SetName("Recruit").SetSlug("join-" + suffix).ExecX(ctx)
	s := NewService(db, zap.NewNop())

	got, total, err := s.List(ctx, ListInput{TenantID: tid, Search: "aloe", Limit: 1})
	if err != nil || total != 2 || len(got) != 1 {
		t.Fatalf("search aloe: total=%d len=%d err=%v, want total 2 and a page of 1", total, len(got), err)
	}
	if _, total, _ = s.List(ctx, ListInput{TenantID: tid, Search: "aloe offer"}); total != 1 {
		t.Fatalf("every word must match: total=%d, want 1", total)
	}
	published := "published"
	if _, total, _ = s.List(ctx, ListInput{TenantID: tid, Search: "aloe", Status: &published}); total != 1 {
		t.Fatalf("search with status: total=%d, want 1", total)
	}
	if _, total, _ = s.List(ctx, ListInput{TenantID: tid}); total != 3 {
		t.Fatalf("no search: total=%d, want 3", total)
	}
}
