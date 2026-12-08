package adsmanager

import (
	"context"
	"errors"
	"testing"
)

type subscribingGraph struct {
	fakeGraph
	calls int
	err   error
}

func (g *subscribingGraph) SubscribePageLeads(_ context.Context, pageToken, pageID string) error {
	g.calls++
	if pageToken != "ptok" || pageID != "pg1" {
		return errors.New("wrong page")
	}
	return g.err
}

// A lead boost subscribes its Page once; a refusal is kept and tried again; other boosts skip it.
func TestSubscribeLeads(t *testing.T) {
	ctx := context.Background()
	p := Plan{Objective: "OUTCOME_LEADS", PageToken: "ptok", PageID: "pg1"}
	g := &subscribingGraph{err: errors.New("refused")}
	st := State{FormID: "f1"}

	subscribeLeads(ctx, g, p, &st)
	if st.LeadsSubscribed || st.LeadsError == "" {
		t.Fatalf("a refusal must be kept: %+v", st)
	}
	g.err = nil
	subscribeLeads(ctx, g, p, &st)
	if !st.LeadsSubscribed || st.LeadsError != "" {
		t.Fatalf("the retry must subscribe: %+v", st)
	}
	subscribeLeads(ctx, g, p, &st)
	if g.calls != 2 {
		t.Fatalf("a subscribed Page is not asked again, calls %d", g.calls)
	}

	other := State{FormID: "f1"}
	subscribeLeads(ctx, g, Plan{Objective: "OUTCOME_ENGAGEMENT", PageToken: "ptok", PageID: "pg1"}, &other)
	subscribeLeads(ctx, g, p, &State{})
	if g.calls != 2 || other.LeadsSubscribed {
		t.Fatal("only a lead boost with a form subscribes")
	}
}
