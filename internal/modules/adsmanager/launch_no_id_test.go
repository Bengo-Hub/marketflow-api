package adsmanager

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func keep(context.Context, State) error      { return nil }
func hasMoney(context.Context) (bool, error) { return true, nil }
func count(g *fakeGraph, call string) (n int) {
	for _, c := range g.calls {
		if c == call {
			n++
		}
	}
	return n
}

// Owner, 2026-12-28 ("why is the campaign paused??"): Meta answered the ad's creation without an id,
// the launch asked five times for the review of no ad and gave up. Such a launch carries on at the
// ad step, with what Meta already made.
func TestLaunchWithoutAnAdGoesBackToMakeIt(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()
	failed := State{Stage: StageFailed, FailedAt: StageReview, Attempts: 5, CampaignID: "c1", AdSetID: "as1", VideoID: "v1", CreativeID: "cr1",
		Error: "gave up after 5 tries: meta ad review: 400 (code 100): Unsupported get request"}
	if err := retryable(CampaignFailed, failed); err != nil {
		t.Fatalf("not retryable: %v", err)
	}
	again := failed
	again.Stage, again.FailedAt, again.Error, again.Attempts = failed.FailedAt, "", "", 0

	g := &fakeGraph{review: []string{"PENDING_REVIEW", "PAUSED"}}
	st, err := Step(ctx, g, plan(now), again, now, hasMoney, keep)
	if err != nil || st.Stage != StageReview || st.AdID != "ad1" || strings.Join(g.calls, ",") != "ad" {
		t.Fatalf("only the ad is made: %+v %v %v", st, g.calls, err)
	}
	st, _ = Step(ctx, g, plan(now), st, now, hasMoney, keep)
	if st, _ = Step(ctx, g, plan(now), st, now, hasMoney, keep); st.Stage != StageLive || strings.Join(g.statuses, ",") != "ad1:ACTIVE,as1:ACTIVE,c1:ACTIVE" {
		t.Fatalf("live: %+v %v", st, g.statuses)
	}

	// The ad is there after all: it is taken, not made a second time.
	g = &fakeGraph{review: []string{"PENDING_REVIEW"}, held: map[string]string{"Holiday": "made-before"}}
	if st, _ = Step(ctx, g, plan(now), again, now, hasMoney, keep); st.AdID != "made-before" || count(g, "ad") != 0 {
		t.Fatalf("the ad Meta holds: %+v %v", st, g.calls)
	}
}

// An ad Meta gave no id for keeps the launch at the ad step, with Meta's answer.
func TestLaunchKeepsMetasAnswerToAnAdWithoutID(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()
	g := &fakeGraph{review: []string{"PAUSED"}, adErrs: []error{errors.New(`meta ad: Meta gave no id for it and answered: {"success":true}`)}}
	st, _ := Step(ctx, g, plan(now), State{Stage: StageAd, AdSetID: "as1", CreativeID: "cr1", CampaignID: "c1"}, now, hasMoney, keep)
	if st.Stage != StageAd || st.AdID != "" || st.Attempts != 1 || !strings.Contains(st.Error, `{"success":true}`) || !st.NextAt.After(now) {
		t.Fatalf("waits at the ad: %+v", st)
	}
	if st, _ = Step(ctx, g, plan(now), st, now, hasMoney, keep); st.Stage != StageReview || st.Error != "" {
		t.Fatalf("the next try: %+v", st)
	}
}

// A review takes up to a day of polls. Faults spread over it do not add up to giving up; five in a
// row do.
func TestReviewFaultsDoNotAddUp(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()
	st := State{Stage: StageReview, AdID: "ad1", AdSetID: "as1", CampaignID: "c1"}
	g := &fakeGraph{review: []string{"PENDING_REVIEW"}}
	for range MaxLaunchAttempts + 1 {
		g.reviewErrs = 1
		if st, _ = Step(ctx, g, plan(now), st, now, hasMoney, keep); st.Attempts != 1 {
			t.Fatalf("a fault: %+v", st)
		}
		if st, _ = Step(ctx, g, plan(now), st, now, hasMoney, keep); st.Stage != StageReview || st.Attempts != 0 || st.Error != "" {
			t.Fatalf("read again: %+v", st)
		}
	}
	g.reviewErrs = 99
	for range MaxLaunchAttempts {
		st, _ = Step(ctx, g, plan(now), st, now, hasMoney, keep)
	}
	if st.Stage != StageFailed || retryable(CampaignFailed, st) != nil {
		t.Fatalf("five in a row: %+v", st)
	}
}

func TestUnfinishedLaunch(t *testing.T) {
	c := func(status string, st State) *ent.Campaign {
		return &ent.Campaign{Status: status, Metadata: map[string]any{"launch": map[string]any{"state": st}}}
	}
	if Unfinished(&ent.Campaign{Status: CampaignPaused}) != nil || Unfinished(c(CampaignPaused, State{Stage: StageLive})) != nil {
		t.Fatal("a campaign that went live, or was never launched, has nothing left")
	}
	if l := Unfinished(c(CampaignLaunching, State{Stage: StageReview})); l == nil || l.Failed || l.Stage != StageReview {
		t.Fatalf("in review: %+v", l)
	}
	if l := Unfinished(c(CampaignFailed, State{Stage: StageFailed, FailedAt: StageAd, Error: "why"})); l == nil || !l.Failed || !l.CanRetry || l.Stage != StageAd || l.Why != "why" {
		t.Fatalf("failed: %+v", l)
	}
}

// The database side: the owner's "I have paid" survives a save the worker had already begun, a
// launch whose account is gone keeps its step for Try again and the owner is told, and one paused
// before it started carries on when resumed.
func TestLaunchRecordInTheDatabase(t *testing.T) {
	db := runAdsDB(t)
	tid, _ := runAdsFixture(t, db, nil)
	ctx := context.Background()
	make1 := func(status string, st State) uuid.UUID {
		return db.Campaign.Create().SetTenantID(tid).SetName("Boost").SetPlatform("meta").SetStatus(status).
			SetMetadata(map[string]any{"quote": "kept", "launch": stored{State: st}}).SaveX(ctx).ID
	}
	read := func(id uuid.UUID) (string, State) {
		c := db.Campaign.GetX(ctx, id)
		if c.Metadata["quote"] != "kept" {
			t.Fatalf("other metadata lost: %v", c.Metadata)
		}
		return c.Status, launchOf(c).State
	}

	waiting := State{Stage: StageFunding, AdID: "ad1", NextAt: time.Now().Add(time.Hour).UTC()}
	id := make1(CampaignLaunching, waiting)
	now := time.Now()
	if err := markPaid(ctx, db, id, now); err != nil {
		t.Fatal(err)
	}
	if _, st := read(id); !st.PaidOK || st.AdID != "ad1" || st.NextAt.After(now.Add(time.Second)) {
		t.Fatalf("paid: %+v", st)
	}
	// The worker read the launch before the owner pressed the button and saves now.
	if err := SaveLaunch(ctx, db, id, stored{State: waiting}, CampaignLaunching); err != nil {
		t.Fatal(err)
	}
	if _, st := read(id); !st.PaidOK || st.Stage != StageFunding {
		t.Fatalf("the payment was forgotten: %+v", st)
	}
	// At any other step the next try keeps its time.
	id = make1(CampaignLaunching, State{Stage: StageAd, NextAt: waiting.NextAt})
	if err := markPaid(ctx, db, id, now); err != nil {
		t.Fatal(err)
	}
	if _, st := read(id); !st.PaidOK || !st.NextAt.Equal(waiting.NextAt) {
		t.Fatalf("paid early: %+v", st)
	}

	// The ad account is not connected any more.
	id = make1(CampaignLaunching, State{Stage: StageAd, AdSetID: "as1"})
	var told []FailedLaunch
	w := &Worker{DB: db, Logger: zap.NewNop(), Now: time.Now, OnFailed: func(_ context.Context, f FailedLaunch) { told = append(told, f) }}
	if err := w.step(ctx, db.Campaign.GetX(ctx, id)); err != nil {
		t.Fatal(err)
	}
	status, st := read(id)
	if status != CampaignFailed || st.FailedAt != StageAd || retryable(status, st) != nil {
		t.Fatalf("no account: %s %+v", status, st)
	}
	if len(told) != 1 || told[0].CampaignID != id || !told[0].CanRetry || !strings.Contains(told[0].Reason, "no longer connected") {
		t.Fatalf("told %+v", told)
	}

	// Paused before it started, resumed: back to launching, nothing sent to Meta (Handler.Meta is nil).
	id = make1(CampaignPaused, State{Stage: StageReview, AdID: "ad1", CampaignID: "c1"})
	if rec := postJSON((&Handler{DB: db, Logger: zap.NewNop()}).Resume, tid, map[string]any{}, id.String()); rec.Code != 200 {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body)
	}
	if status, _ := read(id); status != CampaignLaunching {
		t.Fatalf("resumed as %s", status)
	}
}
