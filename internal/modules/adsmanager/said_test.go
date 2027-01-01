package adsmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// Owner, 2027-01-01: an ad that stopped shows what Meta answered, word for word, beside MarketFlow's
// explanation, so nobody has to take the explanation on trust.
func TestMetasOwnWordsStandBesideTheRemedy(t *testing.T) {
	now := time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
	ctx := context.Background()
	p := plan(now)
	p.Objective = outcomeSales
	held := fmt.Errorf("meta ad: %w", &meta.GraphError{Status: 200, Code: 31, Subcode: 3858385, Message: "This request requires the user to take a pending action: Somebody may have tried to open your account.",
		Title: "Confirm it is you", ForPeople: "Somebody may have tried to open your account.", TraceID: "AbC"})
	g := &fakeGraph{review: []string{"PAUSED"}, adErrs: []error{held}}
	st, _ := Step(ctx, g, p, State{Stage: StageAd, CampaignID: "c1", AdSetID: "as1", CreativeID: "cr1"}, now, hasMoney, keep)
	m := remedyFor(st, "act_1", "c1", true)
	s := m.Said
	if m.Code != RemedyOwner || s == nil || s.By != "Meta" || s.Code != 31 || s.Subcode != 3858385 || s.TraceID != "AbC" || s.Title != "Confirm it is you" ||
		s.Message != "Somebody may have tried to open your account." || s.Step != "making the ad" || s.At == nil || !s.At.Equal(now) {
		t.Fatalf("held: %+v said %+v", m, s)
	}

	// Once it works nothing of the old answer is left.
	st = resumed(stored{State: st, Plan: storedPlan{Start: now}}, now).State
	if st.Said != nil {
		t.Errorf("try again keeps the old answer: %+v", st.Said)
	}
	if st, _ = Step(ctx, g, p, st, now, hasMoney, keep); st.Stage != StageReview || st.Said != nil {
		t.Errorf("after it worked: %+v", st)
	}

	// A field Meta refuses ends the launch at once, also with Meta's words.
	refused := &refusingSet{fakeGraph: &fakeGraph{}, words: "This destination type is not allowed"}
	st, _ = Step(ctx, refused, p, State{Stage: StageAdSet, CampaignID: "c1"}, now, hasMoney, keep)
	if s = remedyFor(st, "act_1", "c1", true).Said; s == nil || s.Code != 100 || s.Message != "This destination type is not allowed" || s.Step != "making the ad set" {
		t.Errorf("a refused ad set: %+v", s)
	}

	// An ad that stopped before the answer was kept still shows what its error text holds.
	old := State{Stage: StageFailed, FailedAt: StageAd, Error: needsOwner + "meta ad: 200 (code 31): This request requires the user to take a pending action: Tunadhani huenda mtu alijaribu."}
	if s = remedyFor(old, "act_1", "", true).Said; s == nil || s.Code != 31 || !strings.HasPrefix(s.Message, "This request requires") || !strings.HasSuffix(s.Message, "alijaribu.") || s.At != nil {
		t.Errorf("an older ad: %+v", s)
	}

	// What MarketFlow found out itself is never passed off as Meta's, and a hold that is over is over.
	for _, why := range []string{videoGone, "the boost's end date passed before it could start", "gave up after 5 tries: meta ad: Meta did not answer: connection reset", holdLifted} {
		if s = remedyFor(State{Stage: StageFailed, FailedAt: StageAd, Error: why}, "act_1", "", true).Said; s != nil {
			t.Errorf("%s is not Meta's: %+v", why, s)
		}
	}
	if saidBy(errors.New("x"), StageAd, now) != nil {
		t.Error("an error of our own became Meta's answer")
	}
}

// issueGraph reviews every ad with issues Meta names.
type issueGraph struct{ *fakeGraph }

func (issueGraph) GetAdReview(context.Context, string, string) (*meta.AdReview, error) {
	return &meta.AdReview{EffectiveStatus: "WITH_ISSUES", Issues: []meta.AdIssue{{Code: 1815869, Summary: "Ad post is not available", Message: "The post was removed.", Level: "AD"}}}, nil
}

// Until 2027-01-01 an ad with issues only said "open it in Ads Manager to see them".
func TestAnAdWithIssuesNamesThem(t *testing.T) {
	now := time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
	st, _ := Step(context.Background(), issueGraph{&fakeGraph{}}, plan(now), State{Stage: StageReview, CampaignID: "c1", AdSetID: "as1", AdID: "ad1"}, now, hasMoney, keep)
	m := remedyFor(st, "act_1", "c1", false)
	if st.Stage != StageFailed || m.Code != RemedyRejected || !strings.Contains(m.Text, "Ad post is not available. The post was removed") ||
		m.Said == nil || m.Said.Code != 1815869 || m.Said.Message != "Ad post is not available. The post was removed." {
		t.Fatalf("%+v %+v %+v", st, m, m.Said)
	}
}
