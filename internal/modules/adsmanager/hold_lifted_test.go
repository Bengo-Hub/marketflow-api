package adsmanager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
)

// An ad for 7 days that waited for its owner gets its 7 days when it goes on, also on Meta, where the
// ad set was made with the old end.
func TestTryAgainGivesTheAdItsDays(t *testing.T) {
	now := time.Date(2027, 1, 4, 8, 0, 0, 0, time.UTC)
	start := now.AddDate(0, 0, -5)
	l := stored{Plan: storedPlan{Start: start, End: start.AddDate(0, 0, 7), Budget: 4550},
		State: State{Stage: StageFailed, FailedAt: StageAd, Error: needsOwner, Attempts: 3, CampaignID: "c1", AdSetID: "as1", CreativeID: "cr1"}}
	r := resumed(l, now)
	if !r.Plan.Start.Equal(now) || !r.Plan.End.Equal(now.AddDate(0, 0, 7)) || !r.State.MoveEnd || r.Plan.Budget != 4550 ||
		r.State.Stage != StageAd || r.State.Error != "" || r.State.Attempts != 0 || r.State.AdSetID != "as1" {
		t.Fatalf("resumed: %+v", r)
	}

	// The end moves on Meta before the ad is made, once; a refusal keeps it for the next try.
	p := plan(now)
	p.End = r.Plan.End
	ctx := context.Background()
	g := &fakeGraph{review: []string{"PENDING_REVIEW"}, endErr: &meta.GraphError{Status: 200, Code: 31, Message: "confirm it is you"}}
	st, _ := Step(ctx, g, p, r.State, now, hasMoney, keep)
	if st.Stage != StageFailed || st.FailedAt != StageAd || !st.MoveEnd || !strings.HasPrefix(st.Error, needsOwner) || len(g.calls) != 0 {
		t.Fatalf("held at the end time: %+v %v", st, g.calls)
	}
	st.Stage, st.FailedAt, st.Error = StageAd, "", ""
	st, _ = Step(ctx, g, p, st, now, hasMoney, keep)
	if st.Stage != StageReview || st.MoveEnd || strings.Join(g.calls, ",") != "end,ad" || g.ends[0] != "as1 2027-01-11T08:00:00Z" {
		t.Fatalf("end time: %+v %v %v", st, g.calls, g.ends)
	}

	// Nothing on Meta yet, a run without an end, and a start that is still to come.
	l.State.AdSetID = ""
	if r = resumed(l, now); r.State.MoveEnd || !r.Plan.End.Equal(now.AddDate(0, 0, 7)) {
		t.Errorf("no ad set yet: %+v", r)
	}
	l.State.AdSetID, l.Plan.End = "as1", time.Time{}
	if r = resumed(l, now); r.State.MoveEnd || !r.Plan.End.IsZero() || !r.Plan.Start.Equal(now) {
		t.Errorf("without an end: %+v", r)
	}
	l.Plan.Start, l.Plan.End = now.AddDate(0, 0, 1), now.AddDate(0, 0, 8)
	if r = resumed(l, now); r.State.MoveEnd || !r.Plan.Start.Equal(l.Plan.Start) || !r.Plan.End.Equal(l.Plan.End) {
		t.Errorf("a start to come: %+v", r)
	}
}

// Facebook passed a test ad: every boost that waited for it says that one press is left, none is
// started, and Try again then moves its dates on the record too.
func TestHoldLifted(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	ctx := context.Background()
	h, p := goalHandler(t, db, tid, &goalGraph{})
	now := time.Now().UTC().Truncate(time.Second)
	p.Currency, p.Budget, p.Objective, p.Start, p.End = "KES", 4550, outcomeSales, now.AddDate(0, 0, -5), now.AddDate(0, 0, 2)
	boost := func(why string, account string) uuid.UUID {
		q := p
		q.AdAccountConnID = account
		return db.Campaign.Create().SetTenantID(tid).SetName("Arctic Sea").SetPlatform("meta").SetStatus(CampaignFailed).SetCreativeVersionID(vid).
			SetStartDate(q.Start).SetEndDate(q.End).SetMetadata(map[string]any{"quote": "kept", "launch": stored{Plan: q,
			State: State{Stage: StageFailed, FailedAt: StageAd, CampaignID: "c1", AdSetID: "as1", CreativeID: "cr1", Error: why}}}).SaveX(ctx).ID
	}
	held := boost(needsOwner+"meta ad: 200 (code 31): pending", p.AdAccountConnID)
	boost("meta ad: 400 (code 100): The account spending limit was reached", p.AdAccountConnID)
	boost(needsOwner, uuid.NewString())

	acc := db.ConnectedAccount.GetX(ctx, uuid.MustParse(p.AdAccountConnID))
	got, err := HoldLifted(ctx, db, acc, now)
	if err != nil || len(got) != 1 || got[0].CampaignID != held || !got[0].CanRetry || got[0].Remedy == nil || got[0].Remedy.Code != RemedyLifted {
		t.Fatalf("lifted: %+v %v", got, err)
	}
	c := db.Campaign.GetX(ctx, held)
	if l := launchOf(c); c.Status != CampaignFailed || l.State.Error != holdLifted || l.State.AdSetID != "as1" || l.Plan.Budget != 4550 || c.Metadata["quote"] != "kept" {
		t.Fatalf("record: %s %+v", c.Status, l)
	}
	if got, err = HoldLifted(ctx, db, acc, now); err != nil || len(got) != 0 {
		t.Fatalf("a second time: %+v %v", got, err)
	}

	if w := postJSON(h.Retry, tid, nil, held.String()); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	c = db.Campaign.GetX(ctx, held)
	l := launchOf(c)
	if c.Status != CampaignLaunching || l.State.Stage != StageAd || l.State.Error != "" || !l.State.MoveEnd || l.Plan.End.Sub(l.Plan.Start) != 7*24*time.Hour ||
		c.EndDate == nil || c.EndDate.Before(now.AddDate(0, 0, 7).Add(-time.Minute)) || c.StartDate == nil || c.StartDate.Before(now.Add(-time.Minute)) {
		t.Fatalf("try again: %s %+v %v %v", c.Status, l, c.StartDate, c.EndDate)
	}
}

// Meta takes a campaign and an ad set from an account it holds, so only an ad it made ends the lock.
func TestOnlyAnAdEndsTheLock(t *testing.T) {
	db := runAdsDB(t)
	tid, _ := runAdsFixture(t, db, nil)
	ctx := context.Background()
	_, p := goalHandler(t, db, tid, &goalGraph{})
	id := uuid.MustParse(p.AdAccountConnID)
	w := &Worker{DB: db, Logger: zap.NewNop()}
	locked := func() bool {
		_, is := metalock.Since(db.ConnectedAccount.GetX(ctx, id), time.Now())
		return is
	}
	w.noteLock(ctx, p.AdAccountConnID, false, State{Stage: StageFailed, FailedAt: StageAd, CampaignID: "c1", AdSetID: "as1", Error: needsOwner + "x"})
	if !locked() {
		t.Fatal("the lock is not kept")
	}
	w.noteLock(ctx, p.AdAccountConnID, false, State{Stage: StageVideo, CampaignID: "c2", AdSetID: "as2"})
	w.noteLock(ctx, p.AdAccountConnID, true, State{Stage: StageReview, CampaignID: "c0", AdSetID: "as0", AdID: "ad0"})
	if !locked() {
		t.Fatal("a campaign, or an ad made before, ended the lock")
	}
	w.noteLock(ctx, p.AdAccountConnID, false, State{Stage: StageReview, CampaignID: "c2", AdSetID: "as2", AdID: "ad2"})
	if locked() {
		t.Fatal("an ad Meta made must end the lock")
	}
}
