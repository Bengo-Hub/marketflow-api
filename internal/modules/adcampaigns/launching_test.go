package adcampaigns

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
)

// Owner, 2026-12-28: "why is the campaign paused??" Nobody had paused it: the launch had failed. The
// list says what is going on, and a resume never switches on a campaign that has no ad to run.
func TestUnfinishedLaunchIsNotJustPaused(t *testing.T) {
	db, tid := endDB(t)
	ctx := context.Background()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID("act_1").SetDisplayName("Shop Meta").SetStatus("active").SaveX(ctx)
	launch := func(ext, status string, state map[string]any) uuid.UUID {
		return db.Campaign.Create().SetTenantID(tid).SetName("Boost " + ext).SetPlatform("meta").SetStatus(status).SetMetaCampaignID(ext).
			SetMetadata(map[string]any{"launch": map[string]any{"state": state, "plan": map[string]any{"objective": "OUTCOME_ENGAGEMENT"}}}).SaveX(ctx).ID
	}
	ids := map[string]uuid.UUID{
		"failed":   launch("failed", "failed", map[string]any{"stage": "failed", "failed_at": "ad", "error": "gave up after 5 tries: Meta gave no id"}),
		"refused":  launch("refused", "failed", map[string]any{"stage": "failed", "failed_at": "review", "review_status": "DISAPPROVED", "error": "Misleading claims"}),
		"review":   launch("review", "launching", map[string]any{"stage": "review"}),
		"funding":  launch("funding", "launching", map[string]any{"stage": "funding"}),
		"stopped":  launch("stopped", "paused", map[string]any{"stage": "review"}),
		"live":     launch("live", "paused", map[string]any{"stage": "live"}),
		"started":  launch("started", "active", map[string]any{"stage": "live", "live_at": time.Now().Add(-time.Minute)}),
		"held":     launch("held", "paused", map[string]any{"stage": "live", "live_at": time.Now().Add(-time.Minute)}),
		"spending": launch("spending", "failed", map[string]any{"stage": "failed", "failed_at": "ad"}),
		"nowa": launch("nowa", "failed", map[string]any{"stage": "failed", "failed_at": "adset",
			"error": "Meta did not accept the audience, budget or goal of this ad: Invalid parameter: Your Page is not linked to a WhatsApp account."}),
		"locked": launch("locked", "failed", map[string]any{"stage": "failed", "failed_at": "campaign",
			"error": "Facebook wants the owner of this ad account to confirm it is really them. Open Meta Ads Manager on Facebook, follow its message, then press Try again. Facebook said: code 31"}),
	}
	src := &fakeSource{platform: Meta, accType: "meta_ad_account"}
	for ext := range ids {
		r := Row{Platform: Meta, ExternalID: ext, Status: StatusPaused, Objective: "Engagement", CanToggle: true, Fixes: statusFixes(metaStatusFixes, "PAUSED", "", "Meta")}
		if ext == "spending" { // switched on by hand in Ads Manager
			r.Status, r.Fixes = StatusActive, nil
		}
		src.rows = append(src.rows, r)
	}
	svc := NewWithSources(db, nil, zap.NewNop(), src)
	res, err := svc.List(ctx, tid, 30, false)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, r := range res.Data {
		rows[r.ExternalID] = r
	}
	for ext, want := range map[string]struct{ status, code, says string }{
		"failed":  {StatusFailed, codeLaunchFailed, "Press Try again"},
		"refused": {StatusFailed, adsmanager.RemedyRejected, "press Request review"},
		"review":  {StatusInReview, codeLaunchRunning, "once Meta approves it"},
		"funding": {StatusInReview, codeLaunchRunning, "press Add funds"},
		"stopped": {StatusPaused, codeLaunchStopped, "Resume it"},
		"live":    {StatusPaused, "PAUSED", "Resume it here"},
		"started": {StatusActive, codeLaunchStarted, "nothing to press"}, // switched on a minute ago, Meta still says paused
		"held":    {StatusPaused, "PAUSED", "Resume it here"},            // and paused by the owner since
		"nowa":    {StatusFailed, adsmanager.RemedyWhatsApp, "Website visits"},
		"locked":  {StatusFailed, adsmanager.RemedyOwner, "Press Start authentication in it"},
	} {
		r := rows[ext]
		if r.Status != want.status || len(r.Fixes) != 1 || r.Fixes[0].Code != want.code ||
			!strings.Contains(r.Fixes[0].Fix+" "+strings.Join(r.Fixes[0].Steps, " "), want.says) {
			t.Errorf("%s: %s %+v", ext, r.Status, r.Fixes)
		}
	}
	// The goal reads as the owner chose it, not as Meta files it.
	if r := rows["started"]; r.Objective != "WhatsApp chats" || r.ResultsAre != "WhatsApp chats" {
		t.Errorf("the goal of a boost for chats: %q, results %q", r.Objective, r.ResultsAre)
	}
	// The cause comes first, in the list as well.
	if r := rows["failed"]; !strings.HasPrefix(r.Fixes[0].Fix, "gave up after 5 tries: Meta gave no id. ") || !strings.Contains(r.StatusReasons[0], "Meta gave no id") {
		t.Errorf("the reason is missing: %s, %v", r.Fixes[0].Fix, r.StatusReasons)
	}
	if f := rows["nowa"].Fixes[0]; !strings.Contains(f.Title, "no WhatsApp number linked") || len(f.Links) != 1 || f.Links[0].URL != adsmanager.WhatsAppLinkURL {
		t.Errorf("a Page without a number: %+v", f)
	}
	if r := rows["spending"]; r.Status != StatusActive || len(r.Fixes) != 0 {
		t.Errorf("a running campaign must show as it is: %s %+v", r.Status, r.Fixes)
	}

	status := func(ext string) string { return db.Campaign.GetX(ctx, ids[ext]).Status }
	set := func(ext string, on bool) error { return svc.SetActive(ctx, tid, Meta, acc.ID.String(), ext, on) }
	if err := set("failed", true); !errors.Is(err, ErrLaunchFailed) || status("failed") != "failed" {
		t.Errorf("resume a failed launch: %v, now %s", err, status("failed"))
	}
	if err := set("review", true); !errors.Is(err, ErrLaunching) || status("review") != "launching" {
		t.Errorf("resume one being set up: %v, now %s", err, status("review"))
	}
	if err := set("stopped", true); err != nil || status("stopped") != "launching" {
		t.Errorf("resume one stopped before it started: %v, now %s", err, status("stopped"))
	}
	if len(src.toggled) != 0 {
		t.Fatalf("Meta was asked %v though there was nothing to switch on", src.toggled)
	}
	if err := set("live", true); err != nil || status("live") != "active" || len(src.toggled) != 1 {
		t.Errorf("resume one that ran: %v, now %s, Meta asked %v", err, status("live"), src.toggled)
	}
	// Pausing a failed one keeps Try again possible.
	if err := set("failed", false); err != nil || status("failed") != "failed" {
		t.Errorf("pause a failed launch: %v, now %s", err, status("failed"))
	}
}
