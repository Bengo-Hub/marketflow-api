package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Bengo-Hub/httpware"
	"go.uber.org/zap"
)

// fal answers 404 for the whole list when one id is gone: the others still get their price.
func TestFalPricesSurviveADeadModel(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var rows []map[string]any
		for _, id := range r.URL.Query()["endpoint_id"] {
			if id == "gone/model" {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			rows = append(rows, map[string]any{"endpoint_id": id, "unit_price": 0.1, "unit": "seconds", "currency": "USD"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"prices": rows})
	}))
	t.Cleanup(srv.Close)
	prev := falPricingBase
	falPricingBase = srv.URL
	t.Cleanup(func() { falPricingBase = prev })

	got, err := falPricesEach(context.Background(), "k", []string{"a/one", "gone/model", "b/two"})
	if err != nil || len(got) != 2 || got["a/one"].UnitPrice != 0.1 || got["b/two"].UnitPrice != 0.1 {
		t.Fatalf("%v %+v", err, got)
	}
	if calls != 4 {
		t.Fatalf("%d calls, want the list and one per id", calls)
	}
	if _, err := falPricesEach(context.Background(), "k", []string{"gone/model"}); err == nil {
		t.Fatal("a single dead id is an error")
	}
}

func TestPassToAI(t *testing.T) {
	status, reply := http.StatusOK, `{"prices":{"gpt-6-luna":{"input_usd_per_m":0.1,"output_usd_per_m":0.5}}}`
	var path, key string
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, key = r.URL.String(), r.Header.Get(httpware.HeaderAPIKey)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(ai.Close)
	h := (&PlatformProviderHandler{logger: zap.NewNop()}).WithAI(ai.URL+"/", "svc")
	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ModelPrices(rec, httptest.NewRequest(http.MethodGet, "/x?provider=openai&models=gpt-6-luna", nil))
		return rec
	}
	if rec := call(); rec.Code != http.StatusOK || rec.Body.String() != reply || key != "svc" ||
		path != "/api/v1/internal/models/prices?models=gpt-6-luna&provider=openai" {
		t.Fatalf("%d %s %s", rec.Code, rec.Body, path)
	}
	status, reply = http.StatusBadRequest, `{"error":"this comparison costs more than the limit"}`
	if rec := call(); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "costs more than the limit") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// The service key refused by marketflow-ai must not read as the person being signed out.
	status, reply = http.StatusUnauthorized, `{"error":"bad key"}`
	if rec := call(); rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "bad key") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec := httptest.NewRecorder()
	h.StartClipTrial(rec, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"scene_url":"https://x/s.jpg"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a comparison with no organisation: %d", rec.Code)
	}
}

// Test asks both saved models: a wrong premium id used to pass.
func TestProbeModelsChecksThePremiumModel(t *testing.T) {
	var asked []string
	probe := func(m string) (string, bool) {
		asked = append(asked, m)
		return "said " + m, m != "bad"
	}
	if msg, ok := probeModels(probe, "main", "premium"); !ok || len(asked) != 2 || !strings.Contains(msg, "main") || !strings.Contains(msg, "premium") {
		t.Fatalf("%s %v %v", msg, ok, asked)
	}
	if msg, ok := probeModels(probe, "main", "bad"); ok || !strings.Contains(msg, "bad") {
		t.Fatalf("%s %v", msg, ok)
	}
	asked = nil
	if _, ok := probeModels(probe, "main", ""); !ok || len(asked) != 1 {
		t.Fatalf("no premium model saved: %v", asked)
	}
	asked = nil
	if _, ok := probeModels(probe, "main", "main"); !ok || len(asked) != 1 {
		t.Fatalf("the same model is asked once: %v", asked)
	}
}
