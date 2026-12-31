package custom_agents

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/admetrics"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/adfigures"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// ListProposals handles GET /api/v1/agents/proposals?status=pending.
func (h *Handler) ListProposals(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	status := r.URL.Query().Get("status")
	switch status {
	case "", ProposalPending, ProposalDone, ProposalOpened, ProposalDismissed, ProposalFailed, ProposalExpired:
	default:
		httpapi.Error(w, http.StatusBadRequest, "invalid_status", "unknown status", nil)
		return
	}
	list, err := h.service.ListProposals(r.Context(), tenantID, status)
	if err != nil {
		h.logger.Error("list proposals", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "list_failed", "failed to list proposals", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"proposals": list})
}

// ApproveProposal handles POST /api/v1/agents/proposals/{id}/approve (approving roles).
func (h *Handler) ApproveProposal(w http.ResponseWriter, r *http.Request) { h.decide(w, r, true) }

// DismissProposal handles POST /api/v1/agents/proposals/{id}/dismiss (approving roles).
func (h *Handler) DismissProposal(w http.ResponseWriter, r *http.Request) { h.decide(w, r, false) }

func (h *Handler) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid id", nil)
		return
	}
	// An agent never approves its own work: only a signed-in person with an approving role.
	by := callerID(r)
	if by == nil {
		httpapi.Error(w, http.StatusForbidden, "person_required", "a proposal is approved by a person", nil)
		return
	}
	if !h.approver(w, r, tenantID) {
		return
	}
	p, err := h.service.DecideProposal(r.Context(), tenantID, id, approve, by)
	switch {
	case err == nil:
		httpapi.JSON(w, http.StatusOK, p)
	case errors.Is(err, ErrProposalNotFound):
		httpapi.Error(w, http.StatusNotFound, "not_found", "proposal not found", nil)
	case errors.Is(err, ErrProposalDecided), errors.Is(err, ErrProposalExpired):
		httpapi.Error(w, http.StatusConflict, "not_pending", err.Error(), nil)
	default:
		h.logger.Error("decide proposal", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "decide_failed", "failed to save the decision", nil)
	}
}

// InternalCreateProposal handles POST /api/v1/internal/agents/proposals (service key): a proposal
// tool call from marketflow-ai during a custom agent run.
func (h *Handler) InternalCreateProposal(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TenantID string         `json:"tenant_id"`
		RunID    string         `json:"run_id"`
		Tool     string         `json:"tool"`
		Args     map[string]any `json:"args"`
		Summary  string         `json:"summary"`
	}
	if err := httpapi.DecodeJSON(r, &in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	tenantID, err1 := uuid.Parse(in.TenantID)
	runID, err2 := uuid.Parse(in.RunID)
	if err1 != nil || err2 != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_ids", "tenant_id and run_id must be UUIDs", nil)
		return
	}
	if in.Args == nil {
		in.Args = map[string]any{}
	}
	p, err := h.service.CreateProposal(r.Context(), ProposalInput{TenantID: tenantID, RunID: runID, Tool: in.Tool, Args: in.Args, Summary: in.Summary})
	switch {
	case err == nil:
		httpapi.JSON(w, http.StatusCreated, p)
	case errors.Is(err, ErrAutopilotNotInPlan):
		httpapi.Error(w, http.StatusForbidden, "plan_required", err.Error(), nil)
	case errors.Is(err, ErrProposalInvalid), errors.Is(err, ErrInvalid):
		httpapi.Error(w, http.StatusBadRequest, "invalid_proposal", err.Error(), nil)
	case errors.Is(err, ErrProposalLimit):
		httpapi.Error(w, http.StatusTooManyRequests, "too_many_proposals", err.Error(), nil)
	case errors.Is(err, ErrAutopilotPlanUnknown):
		httpapi.Error(w, http.StatusServiceUnavailable, "plan_unknown", err.Error(), nil)
	default:
		h.logger.Error("create proposal", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "failed to save the proposal", nil)
	}
}

// CampaignInsight is one campaign's figures for the get_campaign_insights tool.
type CampaignInsight struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Platform string  `json:"platform"`
	Status   string  `json:"status"`
	Spend    float64 `json:"spend"`
	Currency string  `json:"currency,omitempty"`
	Leads    int64   `json:"leads"`
	CPL      float64 `json:"cost_per_lead,omitempty"`
	// Outside marks a campaign made on the ad platform itself: ID is the platform's id, and no
	// proposal can change it.
	Outside bool `json:"made_outside_marketflow,omitempty"`
}

// maxInsights bounds the campaigns one read returns.
const maxInsights = 50

// CampaignInsights sums each campaign's stored daily metrics since days ago, most spend first,
// at most 50 campaigns, the ones made outside MarketFlow included. Read only, tenant scoped.
func CampaignInsights(ctx context.Context, db *ent.Client, tenantID uuid.UUID, days int, now time.Time) ([]CampaignInsight, error) {
	since := now.UTC().AddDate(0, 0, -days)
	var rows []struct {
		CampaignID uuid.UUID `json:"campaign_id"`
		Currency   string    `json:"currency"`
		Spend      float64   `json:"spend"`
		Leads      int64     `json:"leads"`
	}
	err := db.AdMetrics.Query().Where(admetrics.TenantID(tenantID), admetrics.CampaignIDNotNil(), admetrics.DateGTE(since)).
		Modify(func(s *entsql.Selector) {
			c := s.C(admetrics.FieldCampaignID)
			s.Select(c).
				AppendSelectExprAs(entsql.Raw("COALESCE(MAX("+s.C(admetrics.FieldCurrency)+"), '')"), "currency").
				AppendSelectExprAs(entsql.Raw("COALESCE(SUM("+s.C(admetrics.FieldSpend)+"), 0)"), "spend").
				AppendSelectExprAs(entsql.Raw("COALESCE(SUM("+s.C(admetrics.FieldLeads)+" + "+s.C(admetrics.FieldConversions)+"), 0)"), "leads").
				GroupBy(c).OrderBy(entsql.Desc("spend")).Limit(maxInsights)
		}).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.CampaignID)
	}
	known := map[uuid.UUID]*ent.Campaign{}
	if len(ids) > 0 {
		camps, err := db.Campaign.Query().Where(campaign.TenantIDEQ(tenantID), campaign.IDIn(ids...)).
			Select(campaign.FieldID, campaign.FieldName, campaign.FieldPlatform, campaign.FieldStatus).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range camps {
			known[c.ID] = c
		}
	}
	outside, err := adfigures.Outside(ctx, db, tenantID, since, now.UTC())
	if err != nil {
		return nil, err
	}
	out := make([]CampaignInsight, 0, len(rows)+len(outside))
	for _, r := range rows {
		in := CampaignInsight{ID: r.CampaignID.String(), Currency: r.Currency, Spend: r.Spend, Leads: r.Leads}
		if c := known[r.CampaignID]; c != nil {
			in.Name, in.Platform, in.Status = c.Name, c.Platform, c.Status
		}
		out = append(out, in)
	}
	for _, c := range outside {
		out = append(out, CampaignInsight{ID: c.ExternalID, Name: c.Name, Platform: c.Platform, Status: c.Status,
			Currency: c.Currency, Spend: c.Spend, Leads: c.Results, Outside: true})
	}
	for i := range out {
		if c := &out[i]; c.Leads > 0 {
			c.CPL = float64(int64(c.Spend/float64(c.Leads)*100)) / 100
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Spend > out[j].Spend })
	if len(out) > maxInsights {
		out = out[:maxInsights]
	}
	return out, nil
}

// InternalCampaignInsights handles GET /api/v1/internal/agents/campaign-insights?tenant_id=&days=.
func (h *Handler) InternalCampaignInsights(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(r.URL.Query().Get("tenant_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "tenant_id must be a UUID", nil)
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 90 {
		days = 30
	}
	list, err := CampaignInsights(r.Context(), h.service.client, tenantID, days, time.Now())
	if err != nil {
		h.logger.Error("campaign insights", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "read_failed", "campaign figures could not be read", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"days": days, "campaigns": list})
}
