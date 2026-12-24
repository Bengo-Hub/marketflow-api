package creative

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// A video's own budget (owner, 2026-12-05): quality is never cut silently for the per-video cost
// ceiling. When the quote had to show some scenes as plain photos to stay under it, marketflow-ai
// returns the budget that keeps the ad as planned (raise_budget_usd) and its credits; the owner
// raises this video's budget to it, or keeps the cap and renders under it. The raise is stored on
// the version (metadata.budget_usd) and sent with the quote and the render, and the credits
// charged follow the ad's real provider cost as always.

// metaBudgetUSD is the version metadata key of the owner's raised budget.
const metaBudgetUSD = "budget_usd"

// maxBudgetUSD only refuses nonsense: it is the most the platform's own maximum may be set to
// (marketflow-ai's media.MaxRaisedBudgetLimitUSD). marketflow-ai holds a raise to the platform's
// maximum in force (media / routing max_raised_budget_usd, USD 25 by default) and only offers a
// raise that fits under it.
const maxBudgetUSD = 100.0

// SetVideoBudget sets (budget > 0) or clears (0) a video ad's own budget before its render. A new
// budget is a new plan, so the plan the owner approved is cleared and the quote is read again.
func (s *Service) SetVideoBudget(ctx context.Context, tenantID, id uuid.UUID, budget float64) error {
	if math.IsNaN(budget) || budget < 0 || budget > maxBudgetUSD {
		return invalid(fmt.Sprintf("a video's budget is 0 to USD %.0f", maxBudgetUSD))
	}
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if v.Kind != KindVideoAd || (v.Status != StatusScriptReady && v.Status != StatusQueued) {
		return fmt.Errorf("%w: the budget is set before the video is rendered", ErrConflict)
	}
	meta := copyMap(v.Metadata)
	delete(meta, metaBudgetUSD)
	if budget > 0 {
		meta[metaBudgetUSD] = math.Round(budget*100) / 100
	}
	delete(meta, metaGenerationPlan)
	_, err = s.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID), creativeversion.StatusEQ(v.Status)).
		SetMetadata(meta).Save(ctx)
	return err
}

// VideoBudget handles POST /api/v1/creative/versions/{id}/budget {"budget_usd": n}: the video's own
// budget (0 keeps the per-video cap).
// @Summary Raise (or reset) one video ad's budget so it keeps full quality
// @Description Sets the video's own budget in USD before it is rendered (0 goes back to the per-video cap). A new budget is a new plan, so the approved plan is cleared and the quote is read again. 409 once the video is rendering or made.
// @Tags Creative
// @Accept json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version id"
// @Param body body object{budget_usd=number} true "The video's budget in USD, 0 to clear"
// @Success 204
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/budget [post]
func (h *Handler) VideoBudget(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid version id", nil)
		return
	}
	var in struct {
		BudgetUSD float64 `json:"budget_usd"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	if err := h.svc.SetVideoBudget(r.Context(), tid, id, in.BudgetUSD); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
