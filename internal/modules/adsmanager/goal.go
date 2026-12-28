package adsmanager

import (
	"context"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// The goal of a Meta ad (owner, 2026-12-28: "ensure it is leads or sales by default not engagement
// and user can switch if needed").
//
//   - leads: people fill a form on Facebook or Instagram (OUTCOME_LEADS, an instant form)
//   - sales: people message the business on WhatsApp to order (OUTCOME_SALES)
//   - whatsapp: people start a WhatsApp chat (OUTCOME_ENGAGEMENT), only when somebody picks it
//   - traffic: people visit a link (OUTCOME_TRAFFIC)
//
// Meta's click to WhatsApp guide (developers.facebook.com/docs/marketing-api/ad-creative/
// messaging-ads/click-to-whatsapp, read 2026-12-28) allows engagement, leads, sales and traffic
// campaigns for ads that open WhatsApp, optimised for CONVERSATIONS with the Page as promoted object.
const (
	GoalLeads    = "leads"
	GoalSales    = "sales"
	GoalWhatsApp = "whatsapp"
	GoalTraffic  = "traffic"
)

const (
	outcomeLeads      = "OUTCOME_LEADS"
	outcomeSales      = "OUTCOME_SALES"
	outcomeEngagement = "OUTCOME_ENGAGEMENT"
	outcomeTraffic    = "OUTCOME_TRAFFIC"
)

var objectives = map[string]string{GoalLeads: outcomeLeads, GoalSales: outcomeSales, GoalWhatsApp: outcomeEngagement, GoalTraffic: outcomeTraffic}

// errGoal is what a request with another goal is told.
const errGoal = "the goal must be leads, sales, whatsapp or traffic"

// goalOf is the goal of a Meta campaign objective, "" for one MarketFlow does not launch.
func goalOf(outcome string) string {
	for g, o := range objectives {
		if o == outcome {
			return g
		}
	}
	return ""
}

// opensWhatsApp says an ad of this Meta objective opens a WhatsApp chat.
func opensWhatsApp(outcome string) bool {
	return outcome == outcomeEngagement || outcome == outcomeSales
}

// LeadTermsURL is where a Page's owner accepts Meta's lead ads terms. Only they can.
const LeadTermsURL = "https://www.facebook.com/ads/leadgen/tos"

// leadTermsWait bounds the read of the Page's lead ads terms.
const leadTermsWait = 4 * time.Second

// leadTerms reads whether Meta's lead ads terms are accepted on a connected Page; nil when Meta did
// not say, which stops nothing: the launch then shows Meta's own answer.
func (h *Handler) leadTerms(ctx context.Context, page *ent.ConnectedAccount) *bool {
	if h.Meta == nil || page == nil {
		return nil
	}
	tok, err := h.token(ctx, page)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, leadTermsWait)
	defer cancel()
	ok, err := h.Meta.LeadTerms(ctx, tok, page.ExternalID)
	if err != nil {
		h.Logger.Info("lead ads terms not read", zap.String("page", page.ID.String()), zap.Error(err))
		return nil
	}
	return &ok
}

// The two things a form ad needs before Meta takes it.
const (
	needsLeadTerms = "Meta runs form ads only after the owner of the Page accepts its lead ads terms at " + LeadTermsURL + "."
	needsPrivacy   = "A form ad needs your privacy policy link, which Meta shows on the form: add it in Settings, Public profile."
)

// formProblem is why Meta would refuse a form ad now, "" when it would take one. An ad nobody chose a
// goal for then starts as sales on WhatsApp, never as engagement.
func formProblem(terms *bool, privacyURL string) string {
	switch {
	case !strings.HasPrefix(privacyURL, "https://"):
		return needsPrivacy
	case terms != nil && !*terms:
		return needsLeadTerms
	}
	return ""
}

func leadTermsRequired(w http.ResponseWriter) {
	httpapi.Error(w, http.StatusConflict, "lead_terms_required", needsLeadTerms+" Or choose Sales.", map[string]any{"url": LeadTermsURL})
}
