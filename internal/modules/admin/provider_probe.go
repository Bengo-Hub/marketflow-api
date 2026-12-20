package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"go.uber.org/zap"
)

// TestProviderRequest is the POST body for /admin/providers/test.
type TestProviderRequest struct {
	ProviderType string `json:"provider_type"`
	ProviderName string `json:"provider_name"`
	Environment  string `json:"environment"`
}

// TestProviderResponse reports whether credentials actually work against the
// upstream provider. The probe is kept to the cheapest possible call for each
// provider (one-token chat, /me, OAuth token refresh, etc).
type TestProviderResponse struct {
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms"`
	Message   string `json:"message,omitempty"`
}

// TestProvider verifies that the platform-configured credentials for a given
// provider actually work. Each provider_name maps to a specific probe.
//
// @Summary Test a platform provider
// @Description Sends a minimal, provider-specific probe (1-token LLM chat, /me, OAuth refresh, etc) to verify the stored credentials work. Safe to call repeatedly; no state change.
// @Tags Admin - Providers
// @Accept json
// @Produce json
// @Param request body TestProviderRequest true "Which provider to test"
// @Success 200 {object} TestProviderResponse
// @Failure 400 {object} map[string]string
// @Failure 502 {object} map[string]string
// @Security bearerAuth
// @Router /admin/providers/test [post]
func (h *PlatformProviderHandler) TestProvider(w http.ResponseWriter, r *http.Request) {
	var req TestProviderRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	if req.ProviderType == "" || req.ProviderName == "" {
		httpapi.Error(w, http.StatusBadRequest, "missing_params",
			"provider_type and provider_name required", nil)
		return
	}
	if req.Environment == "" {
		req.Environment = "production"
	}

	settings, err := h.loadSettings(r.Context(), req.ProviderType, req.ProviderName, req.Environment)
	if err != nil {
		httpapi.JSON(w, http.StatusOK, TestProviderResponse{OK: false, Message: err.Error()})
		return
	}
	// YouTube and Business Profile may leave the client blank and use the Google Ads one; test
	// the client the connect will really use.
	if settings["client_id"] == "" && (req.ProviderType == google.ProviderYouTube || req.ProviderType == gbp.ProviderType) {
		if c, _, lerr := google.LoadClient(r.Context(), h.client, h.keys, req.ProviderType, req.ProviderName); lerr == nil {
			settings["client_id"] = c.ID
		}
	}

	// A probe may outlast the server's write timeout (10 s by default): Ollama loading a model
	// on first use takes longer, and the cut connection reached the browser as "Network Error".
	// Give this one response room for the slowest probe.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(probeSlowTimeout + 5*time.Second))
	started := time.Now()
	msg, ok := runProbe(r.Context(), req.ProviderType, req.ProviderName, settings)
	latency := time.Since(started).Milliseconds()

	h.logger.Info("provider test",
		zap.String("type", req.ProviderType),
		zap.String("name", req.ProviderName),
		zap.Bool("ok", ok),
		zap.Int64("latency_ms", latency),
	)
	httpapi.JSON(w, http.StatusOK, TestProviderResponse{OK: ok, LatencyMs: latency, Message: msg})
}

func (h *PlatformProviderHandler) loadSettings(ctx context.Context, ptype, pname, env string) (map[string]string, error) {
	rows, err := h.client.ProviderSetting.Query().
		Where(
			providersetting.TenantIDEQ(platformTenantID),
			providersetting.ProviderTypeEQ(ptype),
			providersetting.ProviderNameEQ(pname),
			providersetting.EnvironmentEQ(env),
			providersetting.IsActiveEQ(true),
		).All(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no active settings for %s/%s — save a config first", ptype, pname)
	}
	out := make(map[string]string, len(rows))
	for _, s := range rows {
		// SettingValue decrypts, and re-seals a secret still stored as plain text.
		v, err := h.keys.SettingValue(ctx, h.client, s)
		if err != nil {
			v = s.Value
		}
		out[s.Key] = v
	}
	return out, nil
}

// runProbe dispatches on provider_name. Returns (message, ok). A failing probe
// still returns OK=false with a human-readable reason — never a 5xx from us.
// probeTimeout bounds a normal probe; probeSlowTimeout bounds a self-hosted model that may
// have to load into memory first (Ollama).
const (
	probeTimeout     = 10 * time.Second
	probeSlowTimeout = 45 * time.Second
)

// probeModels asks the main model and, when another one is saved for premium work, that one too, so
// a wrong premium id shows here and not on the first paid job.
func probeModels(probe func(model string) (string, bool), main, premium string) (string, bool) {
	msg, ok := probe(main)
	if premium = strings.TrimSpace(premium); !ok || premium == "" || premium == main {
		return main + ": " + msg, ok
	}
	second, ok := probe(premium)
	if !ok {
		return premium + " (premium): " + second, false
	}
	return main + " and " + premium + " both answered", true
}

func runProbe(ctx context.Context, ptype, pname string, s map[string]string) (string, bool) {
	c := &http.Client{Timeout: probeTimeout}
	if pname == "ollama" {
		c = &http.Client{Timeout: probeSlowTimeout}
	}
	switch pname {
	case "groq":
		return probeOpenAIChat(ctx, c, firstNonEmpty(s["base_url"], "https://api.groq.com/openai/v1"),
			s["api_key"], firstNonEmpty(s["router_model"], "openai/gpt-oss-20b"))
	case "openai":
		return probeModels(func(model string) (string, bool) {
			return probeOpenAIChat(ctx, c, firstNonEmpty(s["base_url"], "https://api.openai.com/v1"), s["api_key"], model)
		}, firstNonEmpty(s["main_model"], "gpt-6-luna"), s["premium_model"])
	case "anthropic":
		return probeModels(func(model string) (string, bool) {
			return probeAnthropicChat(ctx, c, firstNonEmpty(s["base_url"], "https://api.anthropic.com/v1"), s["api_key"], model)
		}, firstNonEmpty(s["main_model"], "claude-haiku-5-5"), s["plus_model"])
	case "ollama":
		return probeOllama(ctx, c, firstNonEmpty(s["base_url"], "http://ollama.shared-infra.svc.cluster.local:11434"),
			firstNonEmpty(s["embedding_model"], "nomic-embed-text"))
	case "tavily":
		return probeTavily(ctx, c, firstNonEmpty(s["base_url"], "https://api.tavily.com"), s["api_key"])
	case "vertex_search":
		return probeVertexSearch(ctx, c, s)
	case "typesafe":
		return probeTypeSafe(ctx, c, firstNonEmpty(s["base_url"], "https://api.typesafe.ai/v1"), s["api_key"], firstNonEmpty(s["model"], "jev-latest"))
	}
	// Any other ai_llm provider with a base URL is an OpenAI-compatible endpoint
	// (OpenRouter, Gemini's OpenAI endpoint, Cerebras): a 1-token chat on its model.
	if ptype == "ai_llm" && s["base_url"] != "" {
		if s["main_model"] == "" {
			return "main_model missing: set the model this provider serves", false
		}
		return probeOpenAIChat(ctx, c, s["base_url"], s["api_key"], s["main_model"])
	}
	// Media generation (Creative Studio): a free, authenticated read per provider
	// tells a valid key from a bad one (checked against each API 2026-10-24).
	if ptype == "media" {
		return probeMedia(ctx, c, pname, s["api_key"])
	}
	// Ad / OAuth-first providers: we can only validate the static app-level bits.
	switch ptype {
	case "meta_ads":
		if pname == "capi" {
			return probeMetaCAPI(ctx, c, s)
		}
		if pname == "threads" {
			if s["app_id"] == "" || s["app_secret"] == "" {
				return "Threads app ID or secret missing", false
			}
			return "Threads app credentials present; the OAuth test runs when a tenant connects Threads", true
		}
		return probeMetaApp(ctx, c, s["app_id"], s["app_secret"])
	case "google_ads", "google_calendar", "youtube", "google_business":
		return probeGoogleOAuthClient(ctx, c, s["client_id"])
	case "linkedin_ads", "tiktok_ads", "x_ads":
		if s["client_id"] != "" || s["app_id"] != "" || s["consumer_key"] != "" {
			return "Client credentials present — full OAuth test runs on tenant connect", true
		}
		return "missing client credentials", false
	case "tiktok":
		// TikTok for Developers (Login Kit + Content Posting): only an authorised user can be
		// asked anything, so the static app credentials are what can be checked.
		if s["client_key"] == "" || s["client_secret"] == "" {
			return "TikTok client key or secret missing", false
		}
		return "TikTok client key and secret present; the OAuth test runs when a business connects TikTok", true
	case "ads":
		// A platform switch row (for example ads/meta meta_enabled), not an external account.
		return "Platform switch, nothing external to test", true
	case "adintel":
		if s["api_key"] == "" {
			return "api_key missing", false
		}
		if pname == "serpapi" {
			return probeSerpAPI(ctx, c, s["api_key"])
		}
		// Serper has no free account call; a real check would spend a search credit.
		return "Key present; a live check would use a search credit", true
	}
	return fmt.Sprintf("no test probe implemented for %s/%s", ptype, pname), false
}

// ── Probes ───────────────────────────────────────────────────────────────

func probeOpenAIChat(ctx context.Context, c *http.Client, baseURL, key, model string) (string, bool) {
	if key == "" {
		return "api_key missing", false
	}
	payload := map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": "Reply with only: ok"}},
	}
	if strings.Contains(baseURL, "api.openai.com") {
		// OpenAI's reasoning models refuse max_tokens, and their thinking counts in this limit.
		payload["max_completion_tokens"] = 256
	} else {
		payload["max_tokens"] = 3
	}
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimSuffix(baseURL, "/")+"/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	return "Chat 1-token probe succeeded", true
}

func probeAnthropicChat(ctx context.Context, c *http.Client, baseURL, key, model string) (string, bool) {
	if key == "" {
		return "api_key missing", false
	}
	body, _ := json.Marshal(map[string]any{
		"model":      model,
		"max_tokens": 4,
		"messages":   []map[string]string{{"role": "user", "content": "Reply with only: ok"}},
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimSuffix(baseURL, "/")+"/messages", bytes.NewReader(body))
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	return "Messages 1-token probe succeeded", true
}

func probeOllama(ctx context.Context, c *http.Client, baseURL, model string) (string, bool) {
	body, _ := json.Marshal(map[string]any{"model": model, "prompt": "hello"})
	req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimSuffix(baseURL, "/")+"/api/embeddings", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return fmt.Sprintf("Ollama did not answer within %s; model %q may still be loading, test again in a minute", c.Timeout, model), false
		}
		return err.Error(), false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	var parsed struct {
		Embedding []float64 `json:"embedding"`
	}
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &parsed); err != nil || len(parsed.Embedding) == 0 {
		return "empty embedding returned", false
	}
	return fmt.Sprintf("Embedding OK (%d dims)", len(parsed.Embedding)), true
}

// probeSerpAPI reads the account endpoint, which is free and reports the searches left.
func probeSerpAPI(ctx context.Context, c *http.Client, key string) (string, bool) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://serpapi.com/account.json?api_key="+url.QueryEscape(key), nil)
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	var acc struct {
		PlanName          string `json:"plan_name"`
		TotalSearchesLeft int    `json:"total_searches_left"`
	}
	_ = json.Unmarshal(b, &acc)
	return fmt.Sprintf("Key valid (%s, %d searches left)", firstNonEmpty(acc.PlanName, "plan unknown"), acc.TotalSearchesLeft), true
}

func probeTavily(ctx context.Context, c *http.Client, baseURL, key string) (string, bool) {
	if key == "" {
		return "api_key missing", false
	}
	body, _ := json.Marshal(map[string]any{
		"api_key": key, "query": "ping", "max_results": 1, "search_depth": "basic",
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimSuffix(baseURL, "/")+"/search", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	return "Search probe succeeded", true
}

// vertexSearchBase is Discovery Engine's host; tests point it at a stub.
var vertexSearchBase = func(location string) string {
	if location == "" || location == "global" {
		return "https://discoveryengine.googleapis.com"
	}
	return "https://" + location + "-discoveryengine.googleapis.com"
}

// probeVertexSearch sends one searchLite query when an API key is set. A service account alone
// is checked for its fields; marketflow-ai's first search proves its access.
func probeVertexSearch(ctx context.Context, c *http.Client, s map[string]string) (string, bool) {
	project, engine := strings.TrimSpace(s["project_id"]), strings.TrimSpace(s["engine_id"])
	if project == "" || engine == "" {
		return "project_id or engine_id missing", false
	}
	if strings.TrimSpace(s["api_key"]) == "" {
		var sa struct {
			ClientEmail string `json:"client_email"`
			PrivateKey  string `json:"private_key"`
		}
		if json.Unmarshal([]byte(s["service_account_json"]), &sa) != nil || sa.ClientEmail == "" || sa.PrivateKey == "" {
			return "set an API key, or a service account JSON with client_email and private_key", false
		}
		return "Service account " + sa.ClientEmail + " is set; the first search checks its access to the engine", true
	}
	loc := firstNonEmpty(strings.TrimSpace(s["location"]), "global")
	serving := firstNonEmpty(strings.TrimSpace(s["serving_config"]), "default_search")
	u := fmt.Sprintf("%s/v1/projects/%s/locations/%s/collections/default_collection/engines/%s/servingConfigs/%s:searchLite?key=%s",
		vertexSearchBase(loc), url.PathEscape(project), url.PathEscape(loc), url.PathEscape(engine), url.PathEscape(serving), url.QueryEscape(s["api_key"]))
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(`{"query":"ping","pageSize":1}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	return "Search probe succeeded", true
}

// probeTypeSafe asks Jev one yes-or-no question (POST /systemone, the call marketflow-ai's
// decide port makes).
func probeTypeSafe(ctx context.Context, c *http.Client, baseURL, key, model string) (string, bool) {
	if key == "" {
		return "api_key missing", false
	}
	body, _ := json.Marshal(map[string]any{
		"model": model, "state": "A probe from MarketFlow.",
		"questions": map[string]any{"ok": map[string]string{"type": "noul", "instructions": "Is this a probe?"}},
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(baseURL, "/")+"/systemone", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	return "TypeSafe answered with " + model, true
}

// probeMetaApp validates app_id + app_secret by requesting an app access token.
func probeMetaApp(ctx context.Context, c *http.Client, appID, appSecret string) (string, bool) {
	if appID == "" || appSecret == "" {
		return "app_id or app_secret missing", false
	}
	u := fmt.Sprintf("https://graph.facebook.com/oauth/access_token?client_id=%s&client_secret=%s&grant_type=client_credentials",
		url.QueryEscape(appID), url.QueryEscape(appSecret))
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	return "App access token issued", true
}

// probeMedia makes one free authenticated read per media provider.
func probeMedia(ctx context.Context, c *http.Client, provider, key string) (string, bool) {
	if key == "" {
		return "api_key missing", false
	}
	var (
		u      string
		header = map[string]string{}
	)
	switch provider {
	case "fal":
		u = "https://api.fal.ai/v1/models/pricing?endpoint_id=fal-ai/bytedance/seedream/v5/lite/edit"
		header["Authorization"] = "Key " + key
	case "higgsfield":
		u = "https://api.higgsfield.ai/models"
		header["Authorization"] = "Key " + key
	case "elevenlabs":
		u = "https://api.elevenlabs.io/v1/user/subscription"
		header["xi-api-key"] = key
	case "creatomate":
		u = "https://api.creatomate.com/v1/templates"
		header["Authorization"] = "Bearer " + key
	default:
		return fmt.Sprintf("no test probe implemented for media/%s", provider), false
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 160)), false
	}
	if provider == "elevenlabs" {
		var sub struct {
			Tier string `json:"tier"`
		}
		_ = json.Unmarshal(b, &sub)
		if sub.Tier == "free" {
			return "Key valid, but the plan is free: its voices may not be used in ads (non-commercial). Upgrade before rendering voice-overs.", true
		}
		return "Key valid (" + sub.Tier + " plan)", true
	}
	return "Key valid", true
}

// probeMetaCAPI sends one event to the dataset with the test event code, so it
// shows on the dataset's Test events tab in Events Manager and is never counted
// as a real conversion. Without a test code nothing is sent.
func probeMetaCAPI(ctx context.Context, c *http.Client, s map[string]string) (string, bool) {
	dataset, token, code := s["dataset_id"], s["access_token"], s["test_event_code"]
	if dataset == "" || token == "" {
		return "dataset_id or access_token missing", false
	}
	if code == "" {
		return "Set a test event code (Events Manager > dataset > Test events) to run the test; nothing was sent", false
	}
	email := sha256.Sum256([]byte("capi-test@codevertexafrica.com"))
	body, _ := json.Marshal(map[string]any{
		"data": []map[string]any{{
			"event_name":    "TestEvent",
			"event_time":    time.Now().Unix(),
			"event_id":      fmt.Sprintf("mf-probe-%d", time.Now().UnixNano()),
			"action_source": "website",
			"user_data":     map[string]any{"em": []string{hex.EncodeToString(email[:])}},
		}},
		"test_event_code": code,
	})
	ver := firstNonEmpty(s["graph_version"], meta.GraphVersion)
	u := fmt.Sprintf("https://graph.facebook.com/%s/%s/events", ver, url.PathEscape(dataset))
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.Do(req)
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%s: %s", resp.Status, truncate(string(b), 200)), false
	}
	var out struct {
		EventsReceived int `json:"events_received"`
	}
	_ = json.Unmarshal(b, &out)
	return fmt.Sprintf("Test event accepted (%d received); check Events Manager > Test events", out.EventsReceived), out.EventsReceived > 0
}

// probeGoogleOAuthClient only verifies the client_id format; the real OAuth
// flow runs when a tenant clicks "Connect".
func probeGoogleOAuthClient(_ context.Context, _ *http.Client, clientID string) (string, bool) {
	if clientID == "" {
		return "client_id missing", false
	}
	if !strings.HasSuffix(clientID, ".apps.googleusercontent.com") {
		return "client_id should end with .apps.googleusercontent.com", false
	}
	return "Client ID format valid — full OAuth test runs on tenant connect", true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
