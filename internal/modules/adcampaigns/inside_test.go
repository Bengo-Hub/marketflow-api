package adcampaigns

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
)

// Owner, 2026-12-30: "aquinaters add is currently active, confirm it is live on meta too". The campaign
// was switched on at Meta, but the ad had been refused: a campaign's own status says nothing about the
// ads in it, so the list reads them.
func TestActiveCampaignIsJudgedByItsAds(t *testing.T) {
	inside := map[string]string{
		"runs":     `{"id":"1","effective_status":"ACTIVE"},{"id":"2","effective_status":"PAUSED"}`,
		"empty":    ``,
		"gone":     `{"id":"3","effective_status":"ARCHIVED"},{"id":"4","effective_status":"DELETED"}`,
		"review":   `{"id":"5","effective_status":"PENDING_REVIEW"},{"id":"6","effective_status":"DISAPPROVED"}`,
		"rejected": `{"id":"7","effective_status":"DISAPPROVED","ad_review_feedback":{"global":{"Personal health":"The ad promises a health result."}}}`,
		"broken":   `{"id":"8","effective_status":"WITH_ISSUES","issues_info":[{"error_summary":"The Page is not published"}]}`,
		"off":      `{"id":"9","effective_status":"ADSET_PAUSED"}`,
		"unpaid":   `{"id":"10","effective_status":"PENDING_BILLING_INFO"}`,
		"mixed":    `{"id":"11","effective_status":"ACTIVE"},{"id":"12","effective_status":"DISAPPROVED"}`,
	}
	var (
		mu    sync.Mutex
		asked []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		id := p[len(p)-2]
		mu.Lock()
		asked = append(asked, id)
		mu.Unlock()
		if id == "unread" {
			http.Error(w, `{"error":{"message":"down","code":2}}`, http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s]}`, inside[id])
	}))
	defer srv.Close()

	var rows []Row
	for id := range inside {
		rows = append(rows, Row{ExternalID: id, Status: StatusActive, PlatformStatus: "ACTIVE"})
	}
	rows = append(rows, Row{ExternalID: "unread", Status: StatusActive}, Row{ExternalID: "paused", Status: StatusPaused},
		Row{ExternalID: "completed", Status: StatusCompleted})
	metaSource{client: meta.NewClient("").WithBase(srv.URL, srv.Client())}.lookInside(context.Background(), "tok", "act_77", rows)

	got := map[string]Row{}
	for _, r := range rows {
		got[r.ExternalID] = r
	}
	for id, want := range map[string]struct{ status, code, says string }{
		"runs":     {StatusActive, "", ""},
		"unread":   {StatusActive, "", ""}, // a failed read changes nothing
		"paused":   {StatusPaused, "", ""},
		"empty":    {StatusNotDelivering, codeNoAds, "There is no ad in this campaign"},
		"gone":     {StatusNotDelivering, codeNoAds, "There is no ad in this campaign"},
		"review":   {StatusInReview, "PENDING_REVIEW", "Meta is reviewing the ads"},
		"rejected": {StatusNotDelivering, "DISAPPROVED", "The ad promises a health result."},
		"broken":   {StatusNotDelivering, "WITH_ISSUES", "The Page is not published"},
		"off":      {StatusNotDelivering, codeAdsOff, "switched off"},
		"unpaid":   {StatusNotDelivering, "PENDING_BILLING_INFO", "payment method"},
		"mixed":    {StatusActive, "DISAPPROVED", "1 of 2 ads"},
	} {
		r := got[id]
		if r.Status != want.status {
			t.Errorf("%s shows %q, want %q", id, r.Status, want.status)
		}
		if want.code == "" {
			if len(r.Fixes) != 0 {
				t.Errorf("%s has nothing to fix: %+v", id, r.Fixes)
			}
			continue
		}
		if len(r.Fixes) != 1 || r.Fixes[0].Code != want.code || !strings.Contains(r.Fixes[0].Title+" "+r.Fixes[0].Fix, want.says) {
			t.Errorf("%s: %+v", id, r.Fixes)
			continue
		}
		f := r.Fixes[0]
		if f.Severity != sevInfo && (len(f.Steps) == 0 || len(f.Links) == 0 || f.Links[0].URL == "") {
			t.Errorf("%s says no steps or no page: %+v", id, f)
		}
		if len(r.StatusReasons) == 0 {
			t.Errorf("%s gives the list no reason", id)
		}
	}
	if !strings.HasSuffix(got["empty"].Fixes[0].Links[0].URL, "/adsmanager/manage/ads?act=77") { // "empty" is no number, so no campaign is chosen
		t.Errorf("the button opens %s", got["empty"].Fixes[0].Links[0].URL)
	}
	for _, id := range asked {
		if id == "paused" || id == "completed" {
			t.Errorf("Meta was asked about %s", id)
		}
	}
}

// A launch that failed and whose campaign somebody switched on in Ads Manager still says why the ad
// never started, as long as no ad is in it. One with a real ad inside shows as it is.
func TestFailedLaunchSwitchedOnByHand(t *testing.T) {
	db, tid := endDB(t)
	ctx := context.Background()
	db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID("act_1").SetDisplayName("Shop Meta").SetStatus("active").SaveX(ctx)
	for _, ext := range []string{"hollow", "real"} {
		db.Campaign.Create().SetTenantID(tid).SetName(ext).SetPlatform("meta").SetStatus("failed").SetMetaCampaignID(ext).
			SetMetadata(map[string]any{"launch": map[string]any{"state": map[string]any{"stage": "failed", "failed_at": "ad",
				"error": "Facebook wants the owner of this ad account to confirm it is really them. Facebook said: meta ad: 200 (code 31): x"}}}).SaveX(ctx)
	}
	src := &fakeSource{platform: Meta, accType: "meta_ad_account", rows: []Row{
		{Platform: Meta, ExternalID: "hollow", Status: StatusNotDelivering, CanToggle: true, Fixes: []Fix{{Code: codeNoAds, Severity: sevBlocking}}},
		{Platform: Meta, ExternalID: "real", Status: StatusActive, CanToggle: true},
	}}
	res, err := NewWithSources(db, nil, zap.NewNop(), src).List(ctx, tid, 30, false)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, r := range res.Data {
		rows[r.ExternalID] = r
	}
	if r := rows["hollow"]; r.Status != StatusFailed || len(r.Fixes) != 1 || r.Fixes[0].Code != adsmanager.RemedyOwner {
		t.Errorf("no ad in it: %s %+v", r.Status, r.Fixes)
	}
	if r := rows["real"]; r.Status != StatusActive || len(r.Fixes) != 0 {
		t.Errorf("an ad runs in it: %s %+v", r.Status, r.Fixes)
	}
}

// An ended campaign needs no advice to resume it, whatever its switch says.
func TestEndedCampaignHasNothingToFix(t *testing.T) {
	past := time.Now().Add(-48 * time.Hour).Format("2006-01-02T15:04:05-0700")
	r := metaRow("77", meta.AccountCampaign{ID: "c1", Status: "PAUSED", EffectiveStatus: "PAUSED", StopTime: past})
	if r.Status != StatusCompleted || len(r.Fixes) != 0 {
		t.Fatalf("ended: %s %+v", r.Status, r.Fixes)
	}
	if r := metaRow("77", meta.AccountCampaign{ID: "c2", Status: "PAUSED", EffectiveStatus: "PAUSED"}); r.Status != StatusPaused || len(r.Fixes) != 1 {
		t.Fatalf("paused: %s %+v", r.Status, r.Fixes)
	}
}

// Owner, 2026-12-30: "for each error provide a solution with link to the page and steps to do on the
// page to solve them". Every state that stops or limits a campaign has its steps.
func TestEveryStuckStateHasSteps(t *testing.T) {
	for name, table := range map[string]map[string]Fix{"google": googleReasonFixes, "meta": metaStatusFixes, "tiktok": tiktokStatusFixes} {
		for code, f := range table {
			steps := fixSteps[code]
			if f.Severity == sevInfo {
				if len(steps) != 0 {
					t.Errorf("%s %s has nothing to do, yet it has steps", name, code)
				}
				continue
			}
			if len(steps) == 0 {
				t.Errorf("%s %s has no steps", name, code)
			}
			for _, s := range steps {
				if strings.ContainsAny(s, "—–§") || !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "?") {
					t.Errorf("%s %s: %q", name, code, s)
				}
			}
		}
	}
	for _, code := range []string{"RETENTION_ONLY", "NEW_CUSTOMERS_ONLY", "AD_STRENGTH_POOR", "AD_STRENGTH_AVERAGE", codeNoAds, codeAdsOff} {
		if len(fixSteps[code]) == 0 {
			t.Errorf("%s has no steps", code)
		}
	}
	f := withGoogleLinks(googleFixes([]string{"BUDGET_CONSTRAINED"}), "123", "9")[0]
	if len(f.Steps) == 0 || len(f.Links) != 1 || !strings.Contains(f.Links[0].URL, "campaigns/settings") {
		t.Fatalf("a limited budget: %+v", f)
	}
}
