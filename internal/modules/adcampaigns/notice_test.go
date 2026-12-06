package adcampaigns

import (
	"context"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/marketflow-api/internal/ent/marketflowrole"
	"github.com/bengobox/marketflow-api/internal/ent/marketflowuser"
	"github.com/bengobox/marketflow-api/internal/ent/userroleassignment"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// waFake records what the notices send; open holds the numbers whose window is open.
type waFake struct {
	open      map[string]bool
	rich      []string
	cta       []string
	templates []waTemplateSend
}

type waTemplateSend struct {
	to, kind, button string
	params           []string
}

func (f *waFake) InWindow(_ context.Context, to string) bool { return f.open[to] }
func (f *waFake) SendRich(_ context.Context, to, text string, _ *notifications.WhatsAppInteractive, _ string) error {
	f.rich = append(f.rich, to+"|"+text)
	return nil
}
func (f *waFake) SendCTA(_ context.Context, to, text, button, link, _ string) error {
	f.cta = append(f.cta, to+"|"+text+"|"+button+"|"+link)
	return nil
}
func (f *waFake) SendTemplate(_ context.Context, to, kind string, params []string, button, _, _ string) (bool, error) {
	f.templates = append(f.templates, waTemplateSend{to: to, kind: kind, button: button, params: params})
	return true, nil
}

func TestPendingTemplateParams(t *testing.T) {
	p := PendingTemplateParams("Jua Kali Salon", BudgetRec{Platform: Google, CampaignName: "Weekend   offer",
		Title: "Raise: daily budget KES 800", Points: []string{"Daily budget KES 500 to KES 800"}})
	want := []string{"Jua Kali Salon", "Google Ads", "Weekend offer", "daily budget KES 500 to KES 800"}
	if strings.Join(p, "|") != strings.Join(want, "|") {
		t.Fatalf("params = %q, want %q", p, want)
	}
	p = PendingTemplateParams("Shop", BudgetRec{Platform: Meta, CampaignID: "123", Title: "Raise: total limit KES 9000"})
	if p[2] != "123" || p[3] != "total limit KES 9000" {
		t.Fatalf("fallbacks: %q", p)
	}
}

// A raise waiting for approval goes with Approve and Not now buttons to a number whose window is
// open, and as the mf_ads_change_pending template (campaign page button) to one whose window is
// closed. No WhatsApp text carries a link.
func TestPendingUsesTheTemplateOutsideTheWindow(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	role := db.MarketflowRole.Create().SetTenantID(tid).SetRoleCode("marketflow_admin").SetName("Admin").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.UserRoleAssignment.Delete().Where(userroleassignment.TenantID(tid)).Exec(ctx)
		_, _ = db.MarketflowUser.Delete().Where(marketflowuser.TenantID(tid)).Exec(ctx)
		_, _ = db.MarketflowRole.Delete().Where(marketflowrole.TenantID(tid)).Exec(ctx)
	})
	for _, n := range []string{"254700000001", "254700000002"} {
		authID := uuid.New()
		u := db.MarketflowUser.Create().SetTenantID(tid).SetAuthServiceUserID(authID).SetEmail(n + "@example.com").SaveX(ctx)
		db.UserRoleAssignment.Create().SetTenantID(tid).SetUserID(u.ID).SetRoleID(role.ID).SetAssignedBy(u.ID).ExecX(ctx)
		rdb.SAdd(ctx, "mf:wa:brief-users:"+tid.String(), authID.String())
		rdb.Set(ctx, creative.AssistantNumberKey(tid, authID.String()), n, 0)
	}
	wa := &waFake{open: map[string]bool{"254700000001": true}}
	n := &Notifier{DB: db, RDB: rdb, WA: wa, AppURL: "https://marketflow.codevertexafrica.com"}
	rec := BudgetRec{ID: "r1", Platform: Google, AccountID: "acc", CampaignID: "c9", CampaignName: "Search",
		Title: "Raise: daily budget KES 800", Points: []string{"Daily budget KES 500 to KES 800"}}
	n.Pending(ctx, tid, rec)

	if len(wa.rich) != 1 || !strings.HasPrefix(wa.rich[0], "254700000001|") || strings.Contains(wa.rich[0], "http") {
		t.Fatalf("in-window send: %q", wa.rich)
	}
	if len(wa.templates) != 1 {
		t.Fatalf("templates: %+v", wa.templates)
	}
	got := wa.templates[0]
	tn := db.Tenant.GetX(ctx, tid)
	if got.to != "254700000002" || got.kind != creative.TemplateAdsChange || got.button != tn.Slug+"/campaigns/live/google/acc/c9" ||
		got.params[0] != tn.Name || got.params[3] != "daily budget KES 500 to KES 800" {
		t.Fatalf("template send: %+v", got)
	}
}

// A record missing its account or campaign id links to the campaigns list, never to a bare
// /campaigns/live path (that reached the campaign page with id "live" and answered 400).
func TestPagePathNeedsEveryPart(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	n := &Notifier{DB: db}
	slug := db.Tenant.GetX(ctx, tid).Slug
	cases := []struct {
		rec  BudgetRec
		want string
	}{
		{BudgetRec{Platform: Google, AccountID: "acc", CampaignID: "c9"}, slug + "/campaigns/live/google/acc/c9"},
		{BudgetRec{Platform: Google, CampaignID: "c9"}, slug + "/campaigns"},
		{BudgetRec{Platform: Google, AccountID: "acc"}, slug + "/campaigns"},
		{BudgetRec{AccountID: "acc", CampaignID: "c9"}, slug + "/campaigns"},
		{BudgetRec{Platform: Google, AccountID: "acc", CampaignID: "a/b"}, slug + "/campaigns/live/google/acc/a%2Fb"},
	}
	for _, c := range cases {
		if got := n.pagePath(ctx, tid, c.rec); got != c.want {
			t.Errorf("pagePath(%+v) = %q, want %q", c.rec, got, c.want)
		}
	}
}
