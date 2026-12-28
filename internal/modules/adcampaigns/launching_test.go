package adcampaigns

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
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
			SetMetadata(map[string]any{"launch": map[string]any{"state": state}}).SaveX(ctx).ID
	}
	ids := map[string]uuid.UUID{
		"failed":   launch("failed", "failed", map[string]any{"stage": "failed", "failed_at": "ad", "error": "gave up after 5 tries: Meta gave no id"}),
		"refused":  launch("refused", "failed", map[string]any{"stage": "failed", "failed_at": "review", "review_status": "DISAPPROVED", "error": "Misleading claims"}),
		"review":   launch("review", "launching", map[string]any{"stage": "review"}),
		"funding":  launch("funding", "launching", map[string]any{"stage": "funding"}),
		"stopped":  launch("stopped", "paused", map[string]any{"stage": "review"}),
		"live":     launch("live", "paused", map[string]any{"stage": "live"}),
		"spending": launch("spending", "failed", map[string]any{"stage": "failed", "failed_at": "ad"}),
	}
	src := &fakeSource{platform: Meta, accType: "meta_ad_account"}
	for ext := range ids {
		r := Row{Platform: Meta, ExternalID: ext, Status: StatusPaused, CanToggle: true, Fixes: statusFixes(metaStatusFixes, "PAUSED", "", "Meta")}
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
		"refused": {StatusFailed, codeLaunchFailed, "Start a new boost"},
		"review":  {StatusInReview, codeLaunchRunning, "once Meta approves it"},
		"funding": {StatusInReview, codeLaunchRunning, "spending limit"},
		"stopped": {StatusPaused, codeLaunchStopped, "Resume it"},
		"live":    {StatusPaused, "PAUSED", "Resume it here"},
	} {
		r := rows[ext]
		if r.Status != want.status || len(r.Fixes) != 1 || r.Fixes[0].Code != want.code || !strings.Contains(r.Fixes[0].Fix, want.says) {
			t.Errorf("%s: %s %+v", ext, r.Status, r.Fixes)
		}
	}
	if r := rows["failed"]; !strings.Contains(r.Fixes[0].Fix, "Meta gave no id") {
		t.Errorf("the reason is missing: %s", r.Fixes[0].Fix)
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
