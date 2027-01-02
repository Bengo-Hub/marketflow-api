package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// 2027-01-02: an ad account's own limit had stopped three ads, and nobody was told. The owner hears
// of it with the way to raise it, and only while an ad waits behind the limit.
func TestOwnerHearsWhenTheAccountsLimitStopsTheAds(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "ad-limit")
	seedTenantAdmin(t, db, tid, "owner@example.com")
	c := metaCampaign(t, db, tid)
	t.Cleanup(func() { _, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx) })
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").SetStatus("active").
		SetExternalID("act_92").SetDisplayName("Amani Ads").SaveX(ctx)
	c.Update().SetConnectedAccountID(acc.ID).ExecX(ctx)

	spent, reads, prepaid := "56900", 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads++
		_, _ = fmt.Fprintf(w, `{"id":"act_92","currency":"KES","is_prepay_account":%v,"spend_cap":"100000","amount_spent":"%s"}`, prepaid, spent)
	}))
	t.Cleanup(srv.Close)
	notif, sent := captureNotifications(t)
	a := NewAdInsights(db, time.Hour, nil, zap.NewNop()).
		WithAccounts(func(context.Context, *ent.ConnectedAccount) (string, bool) { return "tok", true }).
		WithLimitNotice(NewPublishFailureNotice(db, notif, "https://app.example", zap.NewNop()).Limit)
	a.meta = meta.NewClient("").WithBase(srv.URL, srv.Client())
	now := time.Now().UTC()

	a.watchLimit(ctx, acc, now)
	if got := sent(); len(got) != 0 || reads != 1 {
		t.Fatalf("money is left: %d mails, %d reads", len(got), reads)
	}
	spent = "100000"
	a.watchLimit(ctx, acc, now)
	a.watchLimit(ctx, acc, now)
	got := sent()
	if len(got) != 2 {
		t.Fatalf("%d sends", len(got))
	}
	if fmt.Sprint(got[0]) != fmt.Sprint(got[1]) {
		t.Errorf("a second look in the same week is not the same mail:\n%v\n%v", got[0], got[1])
	}
	for _, w := range []string{"Meta has stopped your ads", "Amani Ads", "KES 1000", "\"Leads\"", "asset_id=92", "/settings/ads-setup"} {
		if !strings.Contains(fmt.Sprint(got[0]), w) {
			t.Errorf("the mail lacks %q: %v", w, got[0])
		}
	}
	// Money loaded before the ads run has no limit to raise (2027-01-02: this mail said "Raise the limit").
	prepaid = true
	a.watchLimit(ctx, acc, now)
	if got = sent(); len(got) != 3 {
		t.Fatalf("%d sends", len(got))
	}
	mail := fmt.Sprint(got[2])
	for _, w := range []string{"add money on Meta", "Amani Ads", "KES 1000 loaded", "\"Leads\"", "Press Add funds", "KES 1,160 leaves KES 1,000", "asset_id=92"} {
		if !strings.Contains(mail, w) {
			t.Errorf("the mail lacks %q: %v", w, mail)
		}
	}
	if strings.Contains(mail, "Raise the limit") {
		t.Errorf("the mail still asks for a limit: %v", mail)
	}
	// Nothing waits behind the limit any more.
	c.Update().SetStatus("paused").ExecX(ctx)
	a.watchLimit(ctx, acc, now)
	if len(sent()) != 3 || reads != 4 {
		t.Errorf("an account with nothing running was read: %d mails, %d reads", len(sent()), reads)
	}
}
