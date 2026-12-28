package adsmanager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

type formRefusingGraph struct {
	*fakeGraph
	forms int
}

func (g *formRefusingGraph) CreateLeadForm(context.Context, string, string, meta.LeadFormInput) (string, error) {
	g.forms++
	return "", &meta.GraphError{Status: 400, Code: 100, Message: "Invalid parameter: Missing field(s): FollowUpActionURL"}
}

// The form carries the thank-you link (Meta refuses one without it, 2026-12-07); a refused form
// stops the launch at once and Try again resumes at the creative step, keeping what Meta made.
func TestLeadFormThankYouLinkAndRetry(t *testing.T) {
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	p := plan(now)
	p.Objective, p.WhatsAppNumber, p.PageToken, p.PrivacyURL = "OUTCOME_LEADS", "", "page-token", "https://codevertexafrica.com/privacy-policy"
	if got := followUpURL(p); got != "https://codevertexafrica.com/" {
		t.Fatalf("follow up without a link = %q", got)
	}
	p.Link = "https://marketflow.example/f/tech-explorers"
	if got := followUpURL(p); got != p.Link {
		t.Fatalf("follow up = %q, want the ad's link", got)
	}
	save := func(context.Context, State) error { return nil }
	check := func(context.Context) (bool, error) { return false, nil }

	ok := &fakeGraph{review: []string{"PENDING_REVIEW"}}
	if _, err := Step(context.Background(), ok, p, State{}, now, check, save); err != nil || ok.form.FollowUpURL != p.Link {
		t.Fatalf("form sent without the thank-you link: %+v %v", ok.form, err)
	}

	g := &formRefusingGraph{fakeGraph: &fakeGraph{}}
	st, err := Step(context.Background(), g, p, State{}, now, check, save)
	if err != nil || g.forms != 1 || st.Stage != StageFailed || st.FailedAt != StageCreative || !strings.Contains(st.Error, "FollowUpActionURL") {
		t.Fatalf("state %+v, forms %d, err %v", st, g.forms, err)
	}
	if st.CampaignID == "" || st.AdSetID == "" || st.VideoID == "" {
		t.Fatalf("what Meta made was not kept: %+v", st)
	}
	if err := retryable(CampaignFailed, st); err != nil {
		t.Fatalf("not retryable: %v", err)
	}
	refused := State{Stage: StageFailed, FailedAt: StageReview, AdID: "ad1", Review: "DISAPPROVED"}
	if retryable(CampaignFailed, State{Stage: StageFailed}) == nil || retryable(CampaignActive, st) == nil || retryable(CampaignFailed, refused) == nil {
		t.Fatal("a boost that cannot resume was offered Try again")
	}
	// A review that could not be read is not a no from Meta.
	if err := retryable(CampaignFailed, State{Stage: StageFailed, FailedAt: StageReview, Review: "PENDING_REVIEW"}); err != nil {
		t.Fatalf("an unread review: %v", err)
	}
	// The boost GET carries the same answer, read from the stored launch, for the Try again button.
	stored := func(status string, s State) *ent.Campaign {
		return &ent.Campaign{Status: status, Metadata: map[string]any{"launch": map[string]any{"state": s}}}
	}
	if v := view(stored(CampaignFailed, st)); v["retryable"] != true {
		t.Fatalf("view of a resumable failure: %v", v["retryable"])
	}
	if v := view(stored(CampaignFailed, refused)); v["retryable"] != false {
		t.Fatalf("view of a disapproved boost: %v", v["retryable"])
	}
	if v := view(&ent.Campaign{Status: CampaignActive}); v["retryable"] != false {
		t.Fatalf("view of a live boost: %v", v["retryable"])
	}
}
