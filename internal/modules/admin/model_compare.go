package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"go.uber.org/zap"
)

// Model comparisons on Platform > Providers (owner, 2026-12-16): a platform owner sees what a new
// model costs, and for clips how it looks, before switching. marketflow-ai holds the prices it
// costs calls at and renders the test clips; these routes pass its answers to the console.

const aiCompareTimeout = 20 * time.Second

// WithAI sets where marketflow-ai is and the service key for it.
func (h *PlatformProviderHandler) WithAI(baseURL, serviceKey string) *PlatformProviderHandler {
	h.aiBaseURL, h.aiServiceKey = strings.TrimSuffix(baseURL, "/"), serviceKey
	return h
}

// passToAI calls marketflow-ai and copies its status and JSON body to the caller. It reports
// whether marketflow-ai accepted the call.
func (h *PlatformProviderHandler) passToAI(w http.ResponseWriter, r *http.Request, method, path string, body any) bool {
	if h.aiBaseURL == "" {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "the AI service is not set up here", nil)
		return false
	}
	var rd io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		rd = bytes.NewReader(buf)
	}
	ctx, cancel := context.WithTimeout(r.Context(), aiCompareTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.aiBaseURL+path, rd)
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "bad_request", "the request could not be built", nil)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, h.aiServiceKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.logger.Warn("marketflow-ai not reached", zap.String("path", path), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "ai_unreachable", "the AI service did not answer; try again shortly", nil)
		return false
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		// A 401 or 403 here is this service's key, not the person's sign-in: never sign them out for it.
		status := resp.StatusCode
		if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound {
			h.logger.Error("marketflow-ai refused the call", zap.String("path", path), zap.Int("status", status))
			status, e.Error = http.StatusBadGateway, ""
		}
		httpapi.Error(w, status, "ai_refused", firstNonEmpty(e.Error, "the AI service could not do this right now"), nil)
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
	return true
}

// ModelPrices handles GET /admin/providers/model-prices?provider=openai&models=a,b.
//
// @Summary Text model prices
// @Description List price in USD per million tokens of each text model, as marketflow-ai costs it. A model with no known price is left out.
// @Tags Admin - Providers
// @Produce json
// @Param provider query string true "openai, anthropic or groq"
// @Param models query string true "Comma-separated model ids (up to 20)"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Security bearerAuth
// @Router /admin/providers/model-prices [get]
func (h *PlatformProviderHandler) ModelPrices(w http.ResponseWriter, r *http.Request) {
	q := url.Values{"provider": {r.URL.Query().Get("provider")}, "models": {r.URL.Query().Get("models")}}
	h.passToAI(w, r, http.MethodGet, "/api/v1/internal/models/prices?"+q.Encode(), nil)
}

// ClipTrials handles GET /admin/providers/clip-trials.
//
// @Summary Clip model comparisons
// @Description The clip models a comparison can run with their cost, the cost limit of one comparison and the last comparisons, newest first.
// @Tags Admin - Providers
// @Produce json
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /admin/providers/clip-trials [get]
func (h *PlatformProviderHandler) ClipTrials(w http.ResponseWriter, r *http.Request) {
	h.passToAI(w, r, http.MethodGet, "/api/v1/internal/creative/clip-trials", nil)
}

type clipTrialRequest struct {
	SceneURL  string   `json:"scene_url"`
	Prompt    string   `json:"prompt"`
	Endpoints []string `json:"endpoints"`
}

// StartClipTrial handles POST /admin/providers/clip-trials. It spends real money at fal.ai, up to
// marketflow-ai's limit for one comparison.
//
// @Summary Compare clip models
// @Description Makes one 5 second clip of the same picture on each chosen model. The clips are paid at fal.ai, within the limit of one comparison.
// @Tags Admin - Providers
// @Accept json
// @Produce json
// @Param request body clipTrialRequest true "Picture, motion and two to four models"
// @Success 202 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Security bearerAuth
// @Router /admin/providers/clip-trials [post]
func (h *PlatformProviderHandler) StartClipTrial(w http.ResponseWriter, r *http.Request) {
	var req clipTrialRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims == nil || claims.TenantID == "" {
		httpapi.Error(w, http.StatusBadRequest, "no_tenant", "sign in with an organisation to run a comparison", nil)
		return
	}
	if h.passToAI(w, r, http.MethodPost, "/api/v1/internal/creative/clip-trials", map[string]any{
		"tenant_id": claims.TenantID, "scene_url": req.SceneURL, "prompt": req.Prompt, "endpoints": req.Endpoints}) {
		h.auditRoutes(r.Context(), "admin.clip_models_compared", map[string]string{"models": strings.Join(req.Endpoints, ", ")})
	}
}
