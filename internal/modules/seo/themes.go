package seo

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Search terms into the ads, a first step (growth plan Phase 6): terms people already search where
// the tenant's pages are seen but rarely clicked are offered as Performance Max search themes on
// the Google campaign's setup list. MarketFlow only suggests them; the owner adds them.

// Service config keys (platform row, tenant override).
const (
	KeyThemesMinImpressions = "seo.themes.min_impressions" // default 20
	KeyThemesMaxCTR         = "seo.themes.max_ctr"         // a fraction, default 0.02
)

// themeLimit is the most suggestions returned.
const themeLimit = 15

// ThemeSuggestion is one search term offered as a search theme.
type ThemeSuggestion struct {
	Phrase string `json:"phrase"`
	SearchTerm
}

// SuggestThemes keeps the terms with at least minImpr impressions and a CTR under maxCTR that
// Google would take as a theme and that are not the business's own name, most impressions first.
func SuggestThemes(s *SearchTermsSummary, business string, minImpr, maxCTR float64, n int) []ThemeSuggestion {
	out := []ThemeSuggestion{}
	if s == nil {
		return out
	}
	brand := searchthemes.Normal(business)
	seen := map[string]bool{}
	for _, t := range s.Terms {
		p := searchthemes.Normal(t.Query)
		if p == "" || seen[p] || t.Impressions < minImpr || t.CTR >= maxCTR || len(p) > 80 || !searchthemes.Safe(p) {
			continue
		}
		if brand != "" && strings.Contains(p, brand) {
			continue // people already know the name; a theme should bring the ones who do not
		}
		seen[p] = true
		out = append(out, ThemeSuggestion{Phrase: p, SearchTerm: t})
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].Impressions > out[k].Impressions })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// setupItem is the line on the Google campaign's setup list (adsetup Item shape).
type setupItem struct {
	Key    string            `json:"key"`
	Title  string            `json:"title"`
	Status string            `json:"status"`
	Detail string            `json:"detail"`
	Link   map[string]string `json:"link,omitempty"`
}

// GetSearchThemes godoc
// @Summary Search terms to add as Performance Max search themes
// @Description Terms from Search Console with impressions but a low CTR (seo.themes.min_impressions,
// @Description seo.themes.max_ctr), as a setup list item for the Google campaign page. Read only.
// @Tags SEO
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /seo/search-themes [get]
func (h *Handler) GetSearchThemes(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	t, err := h.DB.Tenant.Query().Where(enttenant.ID(tid)).Select(enttenant.FieldName, enttenant.FieldSlug).Only(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	sum, err := ReadTerms(ctx, h.DB, tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	minImpr := h.number(r, tid, KeyThemesMinImpressions, 20, 1, 1e6)
	maxCTR := h.number(r, tid, KeyThemesMaxCTR, 0.02, 0.001, 0.5)
	themes := SuggestThemes(sum, t.Name, minImpr, maxCTR, themeLimit)
	item := setupItem{Key: "campaign.search_terms", Title: "Search themes from Google Search"}
	switch {
	case sum == nil:
		item.Status, item.Detail = "info", "Connect Search Console to see what people search before they find you."
		item.Link = map[string]string{"label": "Open Search", "url": "/" + t.Slug + "/settings/search"}
	case len(themes) == 0:
		item.Status, item.Detail = "ok", "No search term is seen often and clicked rarely right now."
	default:
		item.Status = "warning"
		item.Detail = fmt.Sprintf("%d searches show your pages but are rarely clicked. Add them as search themes so the ads reach those people.", len(themes))
		item.Link = map[string]string{"label": "See the terms", "url": "/" + t.Slug + "/settings/search#terms"}
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"themes": themes, "item": item})
}

// number is the tenant's (else the platform's) number for key within [lo, hi], else def.
func (h *Handler) number(r *http.Request, tid uuid.UUID, key string, def, lo, hi float64) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(svcconfig.Value(r.Context(), h.DB, tid, key)), 64)
	if err != nil || v < lo || v > hi {
		return def
	}
	return v
}
