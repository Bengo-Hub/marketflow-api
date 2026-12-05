package todayprompts

import (
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Handler serves the owner's view.
type Handler struct {
	svc    *Service
	logger *zap.Logger
}

// NewHandler builds the handler.
func NewHandler(svc *Service, logger *zap.Logger) *Handler {
	return &Handler{svc: svc, logger: logger.Named("today-prompts.handler")}
}

// Get handles GET /api/v1/tenant/today-prompts.
// @Summary "Made for you today": the day's suggested video and poster requests
// @Description Written once a day per business by the Marketing Manager with the Research Analyst and the Strategist, from the brand context, knowledge base, market research, best sellers and the season; cached for the day. While the day's set is being written, the seeded ideas come back with generating true. Tapping one fills the chat box; nothing is sent or charged. A plan with marketflow_story_ideas also gets story ideas (format story), each carrying the whole Story series form in story.
// @Tags MarketingOS
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} Today
// @Security bearerAuth
// @Router /tenant/today-prompts [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID required", nil)
		return
	}
	out, err := h.svc.Get(r.Context(), tid)
	if err != nil {
		h.logger.Warn("today's ideas not read", zap.String("tenant", tid.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "today_prompts_unavailable", "Today's ideas could not be read", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=60")
	_ = json.NewEncoder(w).Encode(out)
}
