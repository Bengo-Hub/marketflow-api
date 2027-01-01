package adsmanager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// wordsReader blocks a message that holds the word it knows.
type wordsReader struct{ banned string }

func (w wordsReader) Review(_ context.Context, _ uuid.UUID, lines []compliance.Line, _, _ string) (compliance.Verdict, error) {
	for _, l := range lines {
		if strings.Contains(l.Text, w.banned) {
			return compliance.Verdict{Status: compliance.StatusBlocked, Findings: []compliance.Finding{{Class: "banned", Line: l.Key, Reason: "a claim"}}}, nil
		}
	}
	return compliance.Verdict{Status: compliance.StatusPass}, nil
}

func (wordsReader) MediaWords(context.Context, uuid.UUID, string, bool) (compliance.Words, error) {
	return compliance.Words{}, nil
}

// Owner, 1 January 2027: an ad that opens WhatsApp asked people to fill out a form. The words change,
// the goal, campaign, ad set, video, budget and days stay, and Try again makes the ad with them.
func TestChangeTextKeepsEverythingElse(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	ctx := context.Background()
	g := &goalGraph{}
	h, p := goalHandler(t, db, tid, g)
	h.Compliance = &compliance.Gate{AI: wordsReader{banned: "cures"}}
	now := time.Now().UTC()
	p.Currency, p.Budget, p.Days, p.Objective = "KES", 2600, 4, outcomeSales
	p.Start, p.End, p.Message, p.Headline = now, now.AddDate(0, 0, 4), "Fill out our quick form", "Omega-3"
	said := &Said{By: "Meta", Message: "pending action", Code: 31}
	old := stored{Plan: p, State: State{Stage: StageFailed, FailedAt: StageAd, Attempts: 5, Error: needsOwner, Said: said, CampaignID: "c1", AdSetID: "as1", VideoID: "v1",
		CreativeID: "cr1", Extras: []ExtraState{{AssetID: "a2", VideoID: "v2", CreativeID: "cr2"}}}}
	id := db.Campaign.Create().SetTenantID(tid).SetName("Omega").SetPlatform("meta").SetStatus(CampaignFailed).SetCreativeVersionID(vid).
		SetMetaCampaignID("c1").SetMetaAdsetID("as1").SetMetadata(map[string]any{"quote": "kept", "launch": old}).SaveX(ctx).ID
	press := func(in TextInput, code int, word string) {
		t.Helper()
		if w := postJSON(h.ChangeText, tid, in, id.String()); w.Code != code || !strings.Contains(w.Body.String(), word) {
			t.Fatalf("%+v: %d %s", in, w.Code, w.Body)
		}
	}

	press(TextInput{}, 400, "write the ad text")
	press(TextInput{Message: strings.Repeat("a", 2001)}, 400, "2,000 characters")
	press(TextInput{Message: "It cures all"}, 409, "compliance_review")
	press(TextInput{Message: p.Message}, 200, `"text_changeable":true`)
	if l := launchOf(db.Campaign.GetX(ctx, id)); l.State.CreativeID != "cr1" || l.Round != 0 {
		t.Fatalf("the same words changed the ad: %+v", l)
	}

	press(TextInput{Message: " Write to us on WhatsApp "}, 200, `"message":"Write to us on WhatsApp"`)
	c := db.Campaign.GetX(ctx, id)
	l := launchOf(c)
	if l.Plan.Message != "Write to us on WhatsApp" || l.Plan.Headline != "Omega-3" || l.Plan.Objective != outcomeSales || l.Plan.Budget != 2600 || c.Metadata["quote"] != "kept" {
		t.Fatalf("plan: %+v", l.Plan)
	}
	if st := l.State; st.CampaignID != "c1" || st.AdSetID != "as1" || st.VideoID != "v1" || st.CreativeID != "" || st.Extras[0].CreativeID != "" || st.Extras[0].VideoID != "v2" {
		t.Fatalf("only what holds the words is made again: %+v", st)
	}
	if st := l.State; c.Status != CampaignFailed || st.Stage != StageFailed || st.FailedAt != StageCreative || st.Error != needsOwner || st.Said == nil || retryable(c.Status, st) != nil {
		t.Fatalf("it waits for Try again with its reason: %s %+v", c.Status, st)
	}
	if c.MetaCampaignID == nil || *c.MetaCampaignID != "c1" || len(g.calls) != 0 {
		t.Fatalf("nothing is asked of Meta: %v %v", c.MetaCampaignID, g.calls)
	}
	// A save begun with the old words is not written over the new ones.
	if err := SaveLaunch(ctx, db, id, old, CampaignLaunching); err != nil {
		t.Fatal(err)
	}
	if l = launchOf(db.Campaign.GetX(ctx, id)); l.Plan.Message != "Write to us on WhatsApp" {
		t.Fatalf("the old words came back: %+v", l.Plan)
	}

	// A new message of another goal is read too.
	if w := postJSON(h.ChangeGoal, tid, GoalInput{Objective: GoalLeads, Message: "It cures all"}, id.String()); w.Code != 409 || !strings.Contains(w.Body.String(), "compliance_review") {
		t.Fatalf("another goal with a banned claim: %d %s", w.Code, w.Body)
	}
}

// Meta rejects an ad for its words: new words can be tried. One that runs or ran keeps its own.
func TestWhichAdsGetOtherWords(t *testing.T) {
	rejected := stored{State: State{Stage: StageFailed, FailedAt: StageReview, Review: "DISAPPROVED", Reasons: []string{"claims"}, CreativeID: "cr1", AdID: "ad1"}}
	if retryable(CampaignFailed, rejected.State) == nil {
		t.Fatal("the same rejected ad is not tried again")
	}
	if st := reworded(rejected, storedPlan{Message: "new"}).State; retryable(CampaignFailed, st) != nil || st.AdID != "" || st.Reasons != nil {
		t.Fatalf("with new words it is: %+v", st)
	}

	db := runAdsDB(t)
	tid, _ := runAdsFixture(t, db, nil)
	ctx := context.Background()
	h := &Handler{DB: db}
	for name, c := range map[string]struct {
		status string
		st     State
	}{
		"live":            {CampaignActive, State{Stage: StageLive, LiveAt: time.Now()}},
		"ran and stopped": {CampaignPaused, State{Stage: StageFailed, LiveAt: time.Now()}},
		"being made":      {CampaignLaunching, State{Stage: StageVideo}},
		"not ours":        {CampaignActive, State{}},
	} {
		id := db.Campaign.Create().SetTenantID(tid).SetName(name).SetPlatform("meta").SetStatus(c.status).
			SetMetadata(map[string]any{"launch": stored{State: c.st}}).SaveX(ctx).ID
		if w := postJSON(h.ChangeText, tid, TextInput{Message: "new"}, id.String()); w.Code != 409 || !strings.Contains(w.Body.String(), "not_changeable") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
