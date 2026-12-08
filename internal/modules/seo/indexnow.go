package seo

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/indexnow"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// KeyIndexNow is the platform's IndexNow key (service config, platform row). The UI serves it at
// /{key}.txt on MarketFlow's own host so the engines can check it; it is public by design.
const KeyIndexNow = "seo.indexnow_key"

// GetIndexNowKey godoc
// @Summary The platform's IndexNow key, for the key file the UI serves
// @Tags Public
// @Produce json
// @Success 200 {object} map[string]string
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /public/indexnow-key [get]
func (h *Handler) GetIndexNowKey(w http.ResponseWriter, r *http.Request) {
	k := strings.TrimSpace(svcconfig.Value(r.Context(), h.DB, uuid.Nil, KeyIndexNow))
	if !indexnow.ValidKey(k) {
		httpapi.Error(w, http.StatusNotFound, "not_set", "no IndexNow key is set", nil)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	httpapi.JSON(w, http.StatusOK, map[string]string{"key": k})
}
