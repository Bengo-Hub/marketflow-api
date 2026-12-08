package adsmanager

import (
	"context"
)

// leadSubscriber is the Meta client's Page leads subscription. It is kept out of Graph so the
// launch fakes need not grow; a Graph without it skips the step.
type leadSubscriber interface {
	SubscribePageLeads(ctx context.Context, pageToken, pageID string) error
}

// subscribeLeads makes sure a lead boost's Page sends its form leads to MarketFlow's webhook.
// It runs on every review poll until it works. A refusal never stops the launch: the error is kept
// on the state (saved with the review step) and the next poll tries again.
func subscribeLeads(ctx context.Context, g Graph, p Plan, st *State) {
	if p.Objective != "OUTCOME_LEADS" || st.FormID == "" || st.LeadsSubscribed {
		return
	}
	s, ok := g.(leadSubscriber)
	if !ok {
		return
	}
	if err := s.SubscribePageLeads(ctx, p.PageToken, p.PageID); err != nil {
		st.LeadsError = err.Error()
		return
	}
	st.LeadsSubscribed, st.LeadsError = true, ""
}
