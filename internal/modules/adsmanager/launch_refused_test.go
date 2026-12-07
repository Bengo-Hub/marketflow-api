package adsmanager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

type refusingGraph struct {
	*fakeGraph
	err   error
	tries int
}

func (g *refusingGraph) CreateCampaign(context.Context, string, string, meta.CampaignInput) (*meta.CampaignResponse, error) {
	g.tries++
	return nil, g.err
}

// A campaign field Meta refuses ends the launch at once with Meta's words; an outage is retried.
func TestLaunchRefusedCampaignFailsAtOnce(t *testing.T) {
	save := func(context.Context, State) error { return nil }
	p := Plan{Name: "Boost", Objective: "OUTCOME_LEADS", Budget: 6, Currency: "USD"}
	g := &refusingGraph{fakeGraph: &fakeGraph{}, err: &meta.GraphError{Status: 400, Code: 100, Message: "Invalid parameter: Must specify True or False."}}
	st, err := Step(context.Background(), g, p, State{}, time.Now(), nil, save)
	if err != nil || g.tries != 1 || st.Stage != StageFailed || !strings.Contains(st.Error, "Must specify") {
		t.Fatalf("state %+v, tries %d, err %v", st, g.tries, err)
	}
	g.err = &meta.GraphError{Status: 500, Code: 2, Message: "Service temporarily unavailable"}
	if st, _ = Step(context.Background(), g, p, State{}, time.Now(), nil, save); st.Stage != StageCampaign || st.Attempts != 1 {
		t.Fatalf("an outage should be retried: %+v", st)
	}
}
